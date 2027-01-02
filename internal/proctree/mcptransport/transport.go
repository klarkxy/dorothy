// Package mcptransport provides a process-tree-aware wrapper around
// mcp.CommandTransport so managed stdio MCP subprocesses and all of their
// descendants are terminated on connection close or failed handshake.
package mcptransport

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"dorothy/internal/proctree"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// DefaultTerminateDuration is the default graceful shutdown wait passed to
// mcp.CommandTransport when CommandTransport.TerminateDuration is <= 0.
const DefaultTerminateDuration = 2 * time.Second

// CommandTransport wraps mcp.CommandTransport with cross-platform process-tree
// isolation (Windows Job Object / Unix process group) so closing the session or
// failing client.Connect terminates the child process and all grandchildren.
type CommandTransport struct {
	Command           *exec.Cmd
	TerminateDuration time.Duration
	MaxLineLength     int

	mu   sync.Mutex
	tree *proctree.Tree
}

var _ mcp.Transport = (*CommandTransport)(nil)

// Connect configures process-tree isolation on Command, starts the subprocess
// via mcp.CommandTransport, attaches the started process tree, and returns a
// connection whose Close terminates the entire process tree.
func (t *CommandTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	if t == nil || t.Command == nil {
		return nil, errors.New("mcptransport: command is required")
	}

	proctree.ConfigureCmd(t.Command)

	td := t.TerminateDuration
	if td <= 0 {
		td = DefaultTerminateDuration
	}

	inner := &mcp.CommandTransport{
		Command:           t.Command,
		TerminateDuration: td,
		MaxLineLength:     t.MaxLineLength,
	}
	conn, err := inner.Connect(ctx)
	if err != nil {
		if t.Command.Process != nil {
			if tree, _ := proctree.Attach(t.Command); tree != nil {
				_ = tree.Kill()
			}
		}
		return nil, err
	}

	// Best-effort attach: Windows falls back to taskkill /T /F if Job Object fails.
	tree, _ := proctree.Attach(t.Command)
	t.mu.Lock()
	t.tree = tree
	t.mu.Unlock()

	return &commandConn{
		Connection:        conn,
		kill:              func() error { return tree.Kill() },
		terminateDuration: td,
	}, nil
}

// Tree returns the attached process tree after Connect has started the command,
// or nil if Connect has not succeeded.
func (t *CommandTransport) Tree() *proctree.Tree {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.tree
}

// Kill terminates the attached process tree if one was started. It is safe for
// repeated and concurrent calls, including on handshake failure paths.
func (t *CommandTransport) Kill() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	tree := t.tree
	cmd := t.Command
	t.mu.Unlock()

	if tree != nil {
		return tree.Kill()
	}
	if cmd != nil && cmd.Process != nil {
		if pt, _ := proctree.Attach(cmd); pt != nil {
			return pt.Kill()
		}
	}
	return nil
}

type commandConn struct {
	mcp.Connection
	kill              func() error
	terminateDuration time.Duration
	hasRead           atomic.Bool
}

func (c *commandConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	msg, err := c.Connection.Read(ctx)
	if err == nil {
		c.hasRead.Store(true)
	}
	return msg, err
}

func (c *commandConn) Close() error {
	kill := c.kill
	if kill == nil {
		kill = func() error { return nil }
	}
	if !c.hasRead.Load() {
		// Handshake failed or was canceled before the subprocess ever replied;
		// terminate the entire process tree immediately so inner Close unblocks
		// without waiting through graceful stdin-EOF/SIGTERM timers.
		killErr := kill()
		closeErr := c.Connection.Close()
		return errors.Join(closeErr, killErr)
	}

	td := c.terminateDuration
	if td <= 0 {
		td = DefaultTerminateDuration
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- c.Connection.Close()
	}()

	var (
		closeErr error
		killErr  error
	)
	timer := time.NewTimer(td)
	defer timer.Stop()

	select {
	case closeErr = <-closeDone:
		killErr = kill()
	case <-timer.C:
		// Graceful stdin-EOF shutdown exceeded terminateDuration; terminate the
		// entire process tree immediately so pipeRWC.Close unblocks instead of
		// waiting through additional SIGTERM/SIGKILL cycles.
		killErr = kill()
		closeErr = <-closeDone
	}
	return errors.Join(closeErr, killErr)
}
