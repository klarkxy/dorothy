package cli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"dorothy/internal/model"
)

func TestRestrictedCallerRefusesDiscoveryFallbackAndForwardsSpoofChecks(t *testing.T) {
	fileSrv, fileReqs := startTestIPCServer(t, "owner-discovery-tok", func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		_ = json.NewEncoder(w).Encode(model.StatusResponse{ActiveAgreements: 9})
	})

	dataDir := t.TempDir()
	writeIPCJSON(t, dataDir, model.IPCInfo{
		Addr:      fileSrv.URL,
		Token:     "owner-discovery-tok",
		PID:       1234,
		StartedAt: time.Now(),
	})

	// 1. Subprocess marked DOROTHY_RESTRICTED=1 clears DOROTHY_TOKEN and sets DOROTHY_HOME to dataDir:
	// must fail closed before sending any request to fileSrv.
	t.Setenv(model.RestrictedCallerEnv, "1")
	t.Setenv("DOROTHY_ADDR", fileSrv.URL)
	t.Setenv("DOROTHY_TOKEN", "")
	t.Setenv("DOROTHY_HOME", dataDir)

	code, _, errOut := runCLI(t, "", "status")
	if code == 0 || !strings.Contains(errOut, "fallback to ipc.json is forbidden") {
		t.Fatalf("expected restricted caller without DOROTHY_TOKEN to refuse ipc.json fallback, got code=%d stderr=%q", code, errOut)
	}
	if len(*fileReqs) != 0 {
		t.Fatalf("restricted caller sent request using discovery fallback: %+v", *fileReqs)
	}

	// 2. Even when DOROTHY_RESTRICTED is unset, partial DOROTHY_ADDR without DOROTHY_TOKEN must not backfill token from ipc.json.
	t.Setenv(model.RestrictedCallerEnv, "")
	code, _, errOut = runCLI(t, "", "status")
	if code == 0 || !strings.Contains(errOut, "partial fallback to ipc.json is forbidden") {
		t.Fatalf("expected partial override to fail closed, got code=%d stderr=%q", code, errOut)
	}
	if len(*fileReqs) != 0 {
		t.Fatalf("partial override contacted discovery server: %+v", *fileReqs)
	}

	// 3. Explicit restricted token + spoof assertion headers reach server and surface 403 error cleanly.
	segSrv, _ := startTestIPCServer(t, "seg_valid_tok", func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		if r.Header.Get("X-Dorothy-Caller") == "owner_client" || r.Header.Get("X-Dorothy-Segment") == "seg-parent" {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(model.IPCError{
				Code:  "identity_spoof_rejected",
				Error: "spoofed identity rejected",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(model.ActionCatalogResponse{
			Actions: []model.ActionSpec{{Name: model.ActionList, Object: "action"}},
		})
	})

	t.Setenv(model.RestrictedCallerEnv, "1")
	t.Setenv("DOROTHY_ADDR", segSrv.URL)
	t.Setenv("DOROTHY_TOKEN", "seg_valid_tok")

	code, _, errOut = runCLI(t, "", "actions", "--as-caller", "owner_client")
	if code == 0 || !strings.Contains(errOut, "identity_spoof_rejected") {
		t.Fatalf("expected 403 identity_spoof_rejected on --as-caller spoof, got code=%d stderr=%q", code, errOut)
	}

	code, out, errOut := runCLI(t, "", "actions")
	if code != 0 || !strings.Contains(out, `"action.list"`) {
		t.Fatalf("expected valid restricted actions call to succeed: code=%d out=%s err=%s", code, out, errOut)
	}
}

func TestConfigGetSetAndActionsCommands(t *testing.T) {
	const tok = "cfg-tok"
	srv, reqs := startTestIPCServer(t, tok, func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/config":
			_ = json.NewEncoder(w).Encode(model.ConfigView{
				Harness:  model.HarnessCodex,
				Theme:    "dark",
				FontSize: 16,
				Address:  "老板",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/config":
			var patch model.ConfigSetRequest
			if err := json.Unmarshal(rec.Body, &patch); err != nil {
				t.Fatalf("decode ConfigSetRequest: %v", err)
			}
			_ = json.NewEncoder(w).Encode(model.ActionInvokeResponse{
				Action:    model.ActionConfigSet,
				Source:    "cli",
				Changed:   true,
				Effective: "immediate",
				Data: model.ConfigView{
					Theme:    *patch.Theme,
					FontSize: *patch.FontSize,
				},
			})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	})

	t.Setenv("DOROTHY_ADDR", srv.URL)
	t.Setenv("DOROTHY_TOKEN", tok)

	code, out, errOut := runCLI(t, "", "config", "get")
	if code != 0 || !strings.Contains(out, `"font_size": 16`) {
		t.Fatalf("config get failed: code=%d out=%s err=%s", code, out, errOut)
	}

	code, out, errOut = runCLI(t, "", "config", "set", "--theme", "dark", "--font-size", "16")
	if code != 0 || !strings.Contains(out, `"changed": true`) {
		t.Fatalf("config set failed: code=%d out=%s err=%s", code, out, errOut)
	}
	if len(*reqs) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(*reqs))
	}
}
