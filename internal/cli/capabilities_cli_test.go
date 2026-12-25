package cli

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dorothy/internal/model"
)

func TestAppCLICommandsEndToEnd(t *testing.T) {
	const tok = "app-cli-tok"
	var lastInvoke model.CapabilityInvokeRequest
	var lastRegister model.CapabilityConnectionConfig
	var lastRevoke model.CapabilityRevokeRequest
	var lastEvent model.CapabilityExternalEvent
	var lastWatch model.CapabilityWaitSpec

	srv, reqs := startTestIPCServer(t, tok, func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/apps":
			_ = json.NewEncoder(w).Encode(model.CapabilityCatalogResponse{
				Connections: []model.CapabilityHealth{{Connection: "github-cli", Kind: model.CapabilityKindCLI, Available: true, State: "ready"}},
				Operations:  []model.CapabilityOperationStatus{{Connection: "github-cli", Operation: "pr-view", CLIUsage: "doro app github-cli pr-view", Available: true}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/apps/register":
			if err := json.Unmarshal(rec.Body, &lastRegister); err != nil {
				t.Fatalf("decode register: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(model.CapabilityHealth{Connection: lastRegister.Name, Kind: lastRegister.Kind, State: "registered"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/apps/github-cli/probe":
			_ = json.NewEncoder(w).Encode(model.CapabilityHealth{Connection: "github-cli", Kind: model.CapabilityKindCLI, Available: true, State: "ready"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/apps/github-cli/ops/pr-view/invoke":
			if err := json.Unmarshal(rec.Body, &lastInvoke); err != nil {
				t.Fatalf("decode invoke: %v", err)
			}
			_ = json.NewEncoder(w).Encode(model.CapabilityInvokeResult{
				State:          model.CapabilityStateOK,
				Confirmation:   model.ConfirmationConfirmed,
				Trackable:      true,
				Source:         "app:github-cli/pr-view",
				Connection:     "github-cli",
				Operation:      "pr-view",
				ObjectRef:      lastInvoke.ObjectRef,
				TargetRevision: lastInvoke.ExpectedRevision,
				Summary:        "confirmed",
				WokeModel:      false,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/apps/github-cli/ops/pr-view/refresh":
			if err := json.Unmarshal(rec.Body, &lastInvoke); err != nil {
				t.Fatalf("decode refresh: %v", err)
			}
			_ = json.NewEncoder(w).Encode(model.CapabilityInvokeResult{
				State:        model.CapabilityStateOK,
				Confirmation: model.ConfirmationConfirmed,
				Trackable:    true,
				Source:       "app:github-cli/pr-view",
				WokeModel:    false,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/apps/github-cli/ops/pr-view/revoke":
			_ = json.Unmarshal(rec.Body, &lastRevoke)
			_ = json.NewEncoder(w).Encode(model.CapabilityRevokeReport{
				Connection:             "github-cli",
				Operation:              "pr-view",
				Revoked:                true,
				Reason:                 lastRevoke.Reason,
				HarnessConfigUntouched: true,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/apps/github-cli/remove":
			_ = json.NewEncoder(w).Encode(model.CapabilityDisconnectReport{
				Connection:               "github-cli",
				Ownership:                model.OwnershipExternal,
				Removed:                  true,
				ExternalProcessUntouched: true,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/apps/watches":
			_ = json.Unmarshal(rec.Body, &lastWatch)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(model.CapabilityWaitRecord{ID: "wait-0001", Connection: lastWatch.Connection, Operation: lastWatch.Operation, Status: "watching"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/apps/watches":
			_ = json.NewEncoder(w).Encode([]model.CapabilityWaitRecord{{ID: "wait-0001", Connection: "github-cli", Status: "watching"}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/apps/events":
			_ = json.Unmarshal(rec.Body, &lastEvent)
			_ = json.NewEncoder(w).Encode([]model.CapabilityEventOutcome{{EventID: lastEvent.EventID, Action: "ignored_stale_revision", WokeModel: false}})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	})

	t.Setenv("DORO_ADDR", srv.URL)
	t.Setenv("DORO_TOKEN", tok)

	// 1. `doro app list`
	code, out, errOut := runCLI(t, "", "app", "list")
	if code != 0 || !strings.Contains(out, `"github-cli"`) {
		t.Fatalf("app list failed: code=%d out=%s err=%s", code, out, errOut)
	}

	// 2. `doro app register --json-stdin`
	regJSON := `{"name":"github-cli","kind":"cli","command":"gh","enabled":true,"operations":[{"name":"pr-view"}]}`
	code, out, errOut = runCLI(t, regJSON, "app", "register", "--json-stdin")
	if code != 0 || lastRegister.Name != "github-cli" {
		t.Fatalf("app register failed: code=%d out=%s err=%s", code, out, errOut)
	}

	// 3. `doro app probe github-cli`
	code, out, errOut = runCLI(t, "", "app", "probe", "github-cli")
	if code != 0 || !strings.Contains(out, `"ready"`) {
		t.Fatalf("app probe failed: code=%d out=%s err=%s", code, out, errOut)
	}

	// 4. `doro app github-cli pr-view --object ... --revision ... -- <args with spaces & quotes>` (V2-04)
	arg1 := `title with spaces`
	arg2 := `it's "quoted" $(noop)`
	code, out, errOut = runCLI(t, "", "app", "github-cli", "pr-view", "--object", "klarkxy/dorothy#15", "--revision", "sha-2", "--", arg1, arg2)
	if code != 0 {
		t.Fatalf("app invoke failed: code=%d out=%s err=%s", code, out, errOut)
	}
	if len(lastInvoke.Args) != 2 || lastInvoke.Args[0] != arg1 || lastInvoke.Args[1] != arg2 {
		t.Fatalf("args were altered or split by CLI: got %#v", lastInvoke.Args)
	}
	if lastInvoke.ObjectRef != "klarkxy/dorothy#15" || lastInvoke.ExpectedRevision != "sha-2" {
		t.Fatalf("unexpected object/rev in invoke request: %+v", lastInvoke)
	}

	// 5. `doro app github-cli pr-view --file <json-file>` and plain text `--file` (client-side read, never FilePath)
	jsonFile := filepath.Join(t.TempDir(), "input.json")
	_ = os.WriteFile(jsonFile, []byte(`{"repo":"klarkxy/dorothy","pr":15}`), 0o600)
	code, _, errOut = runCLI(t, "", "app", "github-cli", "pr-view", "--file", jsonFile)
	if code != 0 || lastInvoke.Input["repo"] != "klarkxy/dorothy" || lastInvoke.FilePath != "" {
		t.Fatalf("app invoke --file json failed: code=%d err=%s req=%+v", code, errOut, lastInvoke)
	}
	textFile := filepath.Join(t.TempDir(), "note.txt")
	_ = os.WriteFile(textFile, []byte("plain text with \"quotes\" & spaces"), 0o600)
	code, _, errOut = runCLI(t, "", "app", "github-cli", "pr-view", "--file", textFile)
	if code != 0 || lastInvoke.Stdin != `plain text with "quotes" & spaces` || lastInvoke.FilePath != "" {
		t.Fatalf("app invoke --file text must send Stdin and empty FilePath: code=%d err=%s req=%+v", code, errOut, lastInvoke)
	}

	// 6. `doro app refresh github-cli pr-view --view view-1`
	code, _, errOut = runCLI(t, "", "app", "refresh", "github-cli", "pr-view", "--view", "view-1")
	if code != 0 || lastInvoke.ViewID != "view-1" {
		t.Fatalf("app refresh failed: code=%d err=%s view=%q", code, errOut, lastInvoke.ViewID)
	}

	// 7. `doro app watch add`, `doro app watch list`, `doro app event`
	watchJSON := `{"connection":"github-cli","operation":"pr-view","object_ref":"klarkxy/dorothy#15","target_revision":"sha-2"}`
	code, out, errOut = runCLI(t, watchJSON, "app", "watch", "add", "--json-stdin")
	if code != 0 || !strings.Contains(out, `"wait-0001"`) {
		t.Fatalf("app watch add failed: code=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = runCLI(t, "", "app", "watch", "list", "--connection", "github-cli")
	if code != 0 || !strings.Contains(out, `"wait-0001"`) {
		t.Fatalf("app watch list failed: code=%d out=%s err=%s", code, out, errOut)
	}
	evJSON := `{"event_id":"ev-1","kind":"review_event","connection":"github-cli","object_ref":"klarkxy/dorothy#15","revision":"sha-old"}`
	code, out, errOut = runCLI(t, evJSON, "app", "event", "--json-stdin")
	if code != 0 || !strings.Contains(out, `"ignored_stale_revision"`) {
		t.Fatalf("app event failed: code=%d out=%s err=%s", code, out, errOut)
	}

	// 8. `doro app revoke` & `doro app remove`
	code, out, errOut = runCLI(t, "", "app", "revoke", "github-cli", "pr-view", "--reason", "V2-71 revoke")
	if code != 0 || lastRevoke.Reason != "V2-71 revoke" || !strings.Contains(out, `"harness_config_untouched": true`) {
		t.Fatalf("app revoke failed: code=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = runCLI(t, "", "app", "remove", "github-cli")
	if code != 0 || !strings.Contains(out, `"external_process_untouched": true`) {
		t.Fatalf("app remove failed: code=%d out=%s err=%s", code, out, errOut)
	}

	// 9. Reserved desktop shell verb (`doro app open ...`) returns clear webview_unavailable without calling IPC.
	beforeCount := len(*reqs)
	code, _, errOut = runCLI(t, "", "app", "open", "https://example.com")
	if code != 1 || !strings.Contains(errOut, "webview_unavailable") || len(*reqs) != beforeCount {
		t.Fatalf("expected reserved verb webview_unavailable without IPC call: code=%d err=%s reqs=%d/%d", code, errOut, len(*reqs), beforeCount)
	}
}

func TestAppListSearch(t *testing.T) {
	srv, _ := startTestIPCServer(t, "search", func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		q := r.URL.Query()
		if r.URL.Path != "/v1/apps" || q.Get("search") != "build & CI" || q.Get("offset") != "20" || q.Get("all") != "true" {
			t.Errorf("request: %s", r.URL)
		}
		_, _ = w.Write([]byte(`{"operations":[]}`))
	})
	t.Setenv("DORO_ADDR", srv.URL)
	t.Setenv("DORO_TOKEN", "search")
	if code, _, errOut := runCLI(t, "", "app", "list", "--search", "build & CI", "--offset", "20", "--all"); code != 0 {
		t.Fatal(errOut)
	}
	if code, _, _ := runCLI(t, "", "app", "list", "--offset", "20"); code == 0 {
		t.Fatal("allowed offset without search")
	}
}
