// Package mcptransport provides a process-tree-aware wrapper around
// mcp.CommandTransport so managed stdio MCP subprocesses and all of their
// descendants are terminated on connection close or failed handshake.
package mcptransport

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"time"

	"dorothy/internal/proctree"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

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

	inner := &mcp.CommandTransport{
		Command:           t.Command,
		TerminateDuration: t.TerminateDuration,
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
		Connection: conn,
		tree:       tree,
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
	tree *proctree.Tree
}

func (c *commandConn) Close() error {
	closeErr := c.Connection.Close()
	killErr := c.tree.Kill()
	if closeErr != nil {
		return closeErr
	}
	return killErr
}
