package core

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"dorothy/internal/model"
)

func TestLocalCoreDoesNotWriteWithoutStoreOwnership(t *testing.T) {
	for _, endpointState := range []string{"healthy", "unreachable"} {
		t.Run(endpointState, func(t *testing.T) {
			dir := t.TempDir()
			first, _, err := StartLocal(t.Context(), LocalOptions{DataDir: dir, Standalone: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = first.Close() })
			path := filepath.Join(dir, "ipc.json")
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if endpointState == "unreachable" {
				// Like a stale endpoint, the discovery file is not the lock.
				var info model.LocalIPCInfo
				if err := json.Unmarshal(before, &info); err != nil {
					t.Fatal(err)
				}
				info.Addr = "http://127.0.0.1:0"
				if err := writeIPCInfoAtomic(path, info); err != nil {
					t.Fatal(err)
				}
				before, err = os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
			}
			called := false
			second, _, err := StartLocal(t.Context(), LocalOptions{
				DataDir: dir,
				PrepareConfig: func() (model.AppConfig, error) {
					called = true
					return model.DefaultConfig(dir), nil
				},
			})
			if second != nil {
				_ = second.Close()
			}
			if err == nil || called {
				t.Fatalf("losing start reached config or opened another Core: called=%v err=%v", called, err)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != string(before) {
				t.Fatalf("losing start replaced discovery: err=%v", err)
			}
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}

			// A leftover malformed discovery file with no DB owner is
			// safe to replace. It never selects where StartLocal writes.
			if err := os.WriteFile(path, []byte("stale"), 0o600); err != nil {
				t.Fatal(err)
			}
			restarted, _, err := StartLocal(t.Context(), LocalOptions{DataDir: dir, Standalone: true})
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			if restarted.IPCInfo().Addr == "" {
				t.Fatal("restarted Core did not publish an endpoint")
			}
		})
	}
}

func TestAgentCredentialCannotUseLocalOwnerRoutes(t *testing.T) {
	dir := t.TempDir()
	engine, _, err := StartLocal(t.Context(), LocalOptions{DataDir: dir, Standalone: true})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()

	agent := engine.IPCInfo()
	for _, endpoint := range []struct{ method, path string }{
		{http.MethodGet, "/v1/local/settings"},
		{http.MethodPost, "/v1/local/messages"},
		{http.MethodPost, "/v1/local/stop"},
	} {
		resp, _ := ipcDo(t, agent, endpoint.method, endpoint.path, nil, true)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s: status=%d", endpoint.method, endpoint.path, resp.StatusCode)
		}
	}
	resp, _ := ipcDo(t, agent, http.MethodGet, "/v1/status", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("old Agent status route no longer works: %d", resp.StatusCode)
	}
	select {
	case <-engine.Done():
		t.Fatal("Agent stopped the Core")
	default:
	}
}

func TestStandaloneCoreCanPauseQueueWithoutModel(t *testing.T) {
	dir := t.TempDir()
	init := func() (model.AppConfig, error) {
		cfg := model.DefaultConfig(dir)
		cfg.Harness.Kind = model.HarnessCustom
		cfg.Harness.Command = []string{filepath.Join(dir, "no-such-agent")}
		return cfg, nil
	}
	engine, _, err := StartLocal(context.Background(), LocalOptions{DataDir: dir, Standalone: true, PrepareConfig: init})
	if err != nil {
		t.Fatal(err)
	}
	if engine.localModelAvailable() {
		t.Fatal("nonexistent model command unexpectedly resolved")
	}
	defer engine.Close()
	if err := engine.Send(model.Command{Kind: model.CmdSendMessage, Text: "owner note"}); err != nil {
		t.Fatal(err)
	}
	// Verify the pending record after the same-directory restart.
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, _, err := StartLocal(t.Context(), LocalOptions{DataDir: dir, Standalone: true, PrepareConfig: init})
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	status := restarted.runtimeStatus()
	messages, err := restarted.history.Recent(10)
	if err != nil || status.PendingQueue != 1 || len(messages) != 1 || messages[0].Text != "owner note" {
		t.Fatalf("restart: pending=%d count=%d error=%v", status.PendingQueue, len(messages), err)
	}
	if status.AgentConnected || status.AgentStarting {
		t.Fatal("an ACP process was started for an unavailable model")
	}
}
