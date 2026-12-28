package acpclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
)

func TestClientForkSessionCapabilityGuardAndRPC(t *testing.T) {
	t.Run("unsupported_never_sends_fork_rpc", func(t *testing.T) {
		var forkRPCCount atomic.Int32
		client := startInlinePipeClient(t, false, &forkRPCCount)
		defer func() { _ = client.Close() }()

		if client.Capabilities().CanFork {
			t.Fatal("expected CanFork=false when agent did not advertise SessionCapabilities.Fork")
		}
		_, err := client.ForkSession(context.Background(), "sess-src-1", t.TempDir(), "", "")
		if !errors.Is(err, ErrForkUnsupported) {
			t.Fatalf("expected ErrForkUnsupported, got %v", err)
		}
		if forkRPCCount.Load() != 0 {
			t.Fatalf("expected ZERO session/fork wire RPCs when CanFork=false, got %d", forkRPCCount.Load())
		}
	})

	t.Run("supported_returns_distinct_forked_session_id", func(t *testing.T) {
		var forkRPCCount atomic.Int32
		client := startInlinePipeClient(t, true, &forkRPCCount)
		defer func() { _ = client.Close() }()

		if !client.Capabilities().CanFork {
			t.Fatal("expected CanFork=true when agent advertised SessionCapabilities.Fork")
		}
		newID, err := client.ForkSession(context.Background(), "sess-src-1", t.TempDir(), "", "")
		if err != nil {
			t.Fatalf("ForkSession: %v", err)
		}
		if newID != "sess-forked-2" {
			t.Fatalf("expected forked session ID sess-forked-2, got %q", newID)
		}
		if forkRPCCount.Load() != 1 {
			t.Fatalf("expected 1 session/fork RPC, got %d", forkRPCCount.Load())
		}
	})
}

func startInlinePipeClient(t *testing.T, advertiseFork bool, forkRPCCount *atomic.Int32) *Client {
	t.Helper()
	clientToAgentR, clientToAgentW := io.Pipe()
	agentToClientR, agentToClientW := io.Pipe()

	agentConn := acp.NewConnection(func(ctx context.Context, method string, params json.RawMessage) (any, *acp.RequestError) {
		switch method {
		case acp.AgentMethodInitialize:
			caps := acp.AgentCapabilities{}
			if advertiseFork {
				caps.SessionCapabilities.Fork = &acp.SessionForkCapabilities{}
			}
			return acp.InitializeResponse{
				ProtocolVersion:   acp.ProtocolVersionNumber,
				AgentCapabilities: caps,
			}, nil
		case "session/fork":
			forkRPCCount.Add(1)
			return acp.UnstableForkSessionResponse{
				SessionId: "sess-forked-2",
			}, nil
		default:
			return map[string]any{}, nil
		}
	}, agentToClientW, clientToAgentR)
	_ = agentConn

	adapter := &acpClientAdapter{}
	conn := newACPConn(adapter, clientToAgentW, agentToClientR)

	c := &Client{
		cwd:     t.TempDir(),
		conn:    conn,
		adapter: adapter,
		stdin:   clientToAgentW,
	}
	c.alive.Store(true)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	initRes, err := conn.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber})
	if err != nil {
		t.Fatalf("inline Initialize: %v", err)
	}
	c.caps = Capabilities{
		ProtocolVersion: int(initRes.ProtocolVersion),
		CanFork:         initRes.AgentCapabilities.SessionCapabilities.Fork != nil,
	}
	t.Cleanup(func() {
		_ = clientToAgentW.Close()
		_ = agentToClientW.Close()
		_ = clientToAgentR.Close()
		_ = agentToClientR.Close()
	})
	return c
}

func TestClientForkSessionIsolatesPerSessionMetadata(t *testing.T) {
	clientToAgentR, clientToAgentW := io.Pipe()
	agentToClientR, agentToClientW := io.Pipe()

	agentConn := acp.NewConnection(func(ctx context.Context, method string, params json.RawMessage) (any, *acp.RequestError) {
		switch method {
		case acp.AgentMethodInitialize:
			return acp.InitializeResponse{
				ProtocolVersion: acp.ProtocolVersionNumber,
				AgentCapabilities: acp.AgentCapabilities{
					SessionCapabilities: acp.SessionCapabilities{
						Fork: &acp.SessionForkCapabilities{},
					},
				},
			}, nil
		case acp.AgentMethodSessionNew:
			return map[string]any{
				"sessionId": "sess-parent-1",
				"modes": map[string]any{
					"currentModeId": "mode-parent",
					"availableModes": []map[string]any{
						{"id": "mode-parent", "name": "Parent"},
					},
				},
				"models": map[string]any{
					"currentModelId": "model-parent",
					"availableModels": []map[string]any{
						{"modelId": "model-parent", "name": "Parent Model"},
					},
				},
			}, nil
		case "session/fork":
			return map[string]any{
				"sessionId": "sess-fork-2",
				"modes": map[string]any{
					"currentModeId": "mode-fork",
					"availableModes": []map[string]any{
						{"id": "mode-fork", "name": "Fork"},
					},
				},
				"models": map[string]any{
					"currentModelId": "model-fork",
					"availableModels": []map[string]any{
						{"modelId": "model-fork", "name": "Fork Model"},
					},
				},
			}, nil
		default:
			return map[string]any{}, nil
		}
	}, agentToClientW, clientToAgentR)
	_ = agentConn

	adapter := &acpClientAdapter{}
	conn := newACPConn(adapter, clientToAgentW, agentToClientR)
	c := &Client{
		cwd:          t.TempDir(),
		conn:         conn,
		adapter:      adapter,
		stdin:        clientToAgentW,
		sessionMetas: make(map[string]ProbeResult),
	}
	adapter.onConfigUpdate = c.handleConfigOptionUpdate
	adapter.onModeUpdate = c.handleCurrentModeUpdate
	c.alive.Store(true)
	t.Cleanup(func() {
		_ = clientToAgentW.Close()
		_ = agentToClientW.Close()
		_ = clientToAgentR.Close()
		_ = agentToClientR.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	initRes, err := conn.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber})
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	c.caps = Capabilities{
		ProtocolVersion: int(initRes.ProtocolVersion),
		CanFork:         initRes.AgentCapabilities.SessionCapabilities.Fork != nil,
	}

	parentID, err := c.NewSession(ctx, t.TempDir(), "", "")
	if err != nil || parentID != "sess-parent-1" {
		t.Fatalf("NewSession: id=%q err=%v", parentID, err)
	}
	forkID, err := c.ForkSession(ctx, parentID, t.TempDir(), "", "")
	if err != nil || forkID != "sess-fork-2" {
		t.Fatalf("ForkSession: id=%q err=%v", forkID, err)
	}

	// Primary client SessionMetadata() and parent's per-session metadata must remain untouched.
	if got := c.SessionMetadata(); got.CurrentModel != "model-parent" || got.CurrentMode != "mode-parent" {
		t.Fatalf("ForkSession clobbered primary SessionMetadata: %+v", got)
	}
	if got := c.SessionMetadataFor(parentID); got.CurrentModel != "model-parent" || got.CurrentMode != "mode-parent" {
		t.Fatalf("ForkSession clobbered parent SessionMetadataFor: %+v", got)
	}
	if got := c.SessionMetadataFor(forkID); got.CurrentModel != "model-fork" || got.CurrentMode != "mode-fork" {
		t.Fatalf("expected isolated fork metadata, got %+v", got)
	}
}
