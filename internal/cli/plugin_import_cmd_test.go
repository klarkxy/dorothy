package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"dorothy/internal/core"
	"dorothy/internal/model"
)

func createSamplePluginDir(t *testing.T, withHooks bool, withSkills bool) string {
	t.Helper()
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}

	mustWrite("plugin.json", `{
  "$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
  "name": "sample-toolkit",
  "displayName": "Sample Toolkit",
  "version": "1.1.0",
  "description": "Sample v1.1.0 plugin",
  "extensions": {
    "ai.dorothy": {
      "display_name": "Sample Toolkit Card",
      "icon": "plug",
      "category": "devtools"
    }
  }
}`)

	mustWrite("mcp.json", `{
  "$schema": "https://agent-plugins.org/schemas/1.1.0/mcp.schema.json",
  "mcpServers": {
    "github-mcp": {
      "type": "stdio",
      "command": "npx",
      "args": ["-y", "@example/github-mcp"],
      "env": {
        "GITHUB_TOKEN": "${GITHUB_TOKEN}"
      }
    },
    "docs-http": {
      "type": "streamable-http",
      "url": "https://docs.example.com/mcp"
    }
  }
}`)

	if withHooks {
		// Malformed on purpose: proves CLI never parses or executes hooks.json.
		mustWrite("hooks.json", `<<< NOT JSON - MUST BE IGNORED >>>`)
	}
	if withSkills {
		mustWrite("skills/review-pr/SKILL.md", "# Review PR\nHint-only skill")
	}
	return dir
}

func TestAppImportPluginDryRunAndInteractiveConfirm(t *testing.T) {
	pluginDir := createSamplePluginDir(t, true, true)

	// Ensure offline --dry-run succeeds even without DOROTHY_ADDR/DOROTHY_TOKEN.
	t.Setenv("DOROTHY_ADDR", "")
	t.Setenv("DOROTHY_TOKEN", "")
	t.Setenv("DOROTHY_OWNER_TOKEN", "")
	t.Setenv("DOROTHY_HOME", t.TempDir())

	// 1. Human-readable --dry-run preview
	code, out, errOut := runCLI(t, "", "app", "import-plugin", pluginDir, "--dry-run")
	if code != 0 {
		t.Fatalf("dry-run failed: code=%d out=%s err=%s", code, out, errOut)
	}
	for _, want := range []string{
		"Sample Toolkit Card",
		"github-mcp",
		"docs-http",
		"GITHUB_TOKEN",
		"hooks.json detected and explicitly ignored",
		"Skill Path Hints",
		"SKILL.md",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("dry-run preview missing %q:\n%s", want, out)
		}
	}

	// 2. JSON --dry-run preview
	code, out, errOut = runCLI(t, "", "app", "import-plugin", pluginDir, "--dry-run", "--json")
	if code != 0 {
		t.Fatalf("dry-run --json failed: code=%d out=%s err=%s", code, out, errOut)
	}
	var parsed pluginImportOutput
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("decode dry-run json: %v\n%s", err, out)
	}
	if !parsed.DryRun || parsed.Imported || !parsed.HooksIgnored || len(parsed.SkillHints) != 1 || len(parsed.Connections) != 2 {
		t.Fatalf("unexpected dry-run json payload: %+v", parsed)
	}

	// 3. --json without --dry-run or --yes is rejected as usage error.
	code, _, errOut = runCLI(t, "", "app", "import-plugin", pluginDir, "--json")
	if code != 2 || !strings.Contains(errOut, "--dry-run") {
		t.Fatalf("expected usage error for --json without --dry-run/--yes: code=%d err=%s", code, errOut)
	}

	// 4. Interactive decline makes ZERO IPC calls and returns non-zero.
	const tok = "import-tok"
	srv, reqs := startTestIPCServer(t, tok, func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/apps":
			_ = json.NewEncoder(w).Encode(model.CapabilityCatalogResponse{})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/apps/register":
			var cfg model.CapabilityConnectionConfig
			if err := json.Unmarshal(rec.Body, &cfg); err != nil {
				t.Fatalf("decode register: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(model.CapabilityHealth{
				Connection: cfg.Name,
				Kind:       cfg.Kind,
				Ownership:  cfg.Ownership,
				State:      "registered",
			})
		default:
			t.Fatalf("unexpected IPC call: %s %s", r.Method, r.URL.Path)
		}
	})
	t.Setenv("DOROTHY_ADDR", srv.URL)
	t.Setenv("DOROTHY_TOKEN", tok)

	code, out, errOut = runCLI(t, "n\n", "app", "import-plugin", pluginDir)
	if code != 1 || !strings.Contains(errOut, "cancelled") || len(*reqs) != 0 {
		t.Fatalf("expected clean cancellation with 0 IPC calls: code=%d reqs=%d err=%s out=%s", code, len(*reqs), errOut, out)
	}

	// 5. Interactive confirm ("yes") registers both MCP servers.
	code, out, errOut = runCLI(t, "yes\n", "app", "import-plugin", pluginDir)
	if code != 0 || !strings.Contains(out, "Imported 2 managed MCP connection(s)") || !strings.Contains(out, "hooks.json") {
		t.Fatalf("interactive yes failed: code=%d out=%s err=%s", code, out, errOut)
	}
	if len(*reqs) != 3 { // 1 GET /v1/apps?all=true + 2 POST /v1/apps/register
		t.Fatalf("expected 3 IPC calls (preflight + 2 registers), got %d", len(*reqs))
	}
}

func TestAppImportPluginValidationErrorsAndRollback(t *testing.T) {
	// 1. Unknown top-level field in plugin.json rejected cleanly with field name and 0 IPC calls.
	badDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(badDir, "plugin.json"), []byte(`{
  "$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
  "name": "bad-cli",
  "unexpectedField": 42
}`), 0o600)
	_ = os.WriteFile(filepath.Join(badDir, "mcp.json"), []byte(`{"mcpServers":{"s1":{"type":"stdio","command":"npx"}}}`), 0o600)

	code, _, errOut := runCLI(t, "", "app", "import-plugin", badDir, "--dry-run")
	if code != 2 || !strings.Contains(errOut, "unexpectedField") || !strings.Contains(errOut, "unknown_top_level_field") {
		t.Fatalf("expected field-level rejection for unexpectedField: code=%d err=%s", code, errOut)
	}

	// 2. Conflict preflight check & partial-failure rollback on multi-server import.
	pluginDir := createSamplePluginDir(t, false, false)
	const tok = "rollback-tok"
	var removed []string
	failSecond := false
	preExisting := true

	srv, reqs := startTestIPCServer(t, tok, func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/apps":
			cat := model.CapabilityCatalogResponse{}
			if preExisting {
				cat.Connections = []model.CapabilityHealth{{Connection: "docs-http"}}
			}
			_ = json.NewEncoder(w).Encode(cat)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/apps/register":
			var cfg model.CapabilityConnectionConfig
			_ = json.Unmarshal(rec.Body, &cfg)
			if failSecond && cfg.Name == "github-mcp" {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(model.IPCError{Code: "storage_error", Error: "disk full"})
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(model.CapabilityHealth{Connection: cfg.Name, Kind: cfg.Kind, State: "registered"})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/apps/") && strings.HasSuffix(r.URL.Path, "/remove"):
			name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/apps/"), "/remove")
			removed = append(removed, name)
			_ = json.NewEncoder(w).Encode(model.CapabilityDisconnectReport{Connection: name, Removed: true})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	})
	t.Setenv("DOROTHY_ADDR", srv.URL)
	t.Setenv("DOROTHY_TOKEN", tok)

	// Without --overwrite, pre-existing docs-http aborts before any POST /v1/apps/register.
	code, _, errOut = runCLI(t, "", "app", "import-plugin", pluginDir, "--yes")
	if code != 1 || !strings.Contains(errOut, "docs-http") || !strings.Contains(errOut, "--overwrite") || len(*reqs) != 1 {
		t.Fatalf("expected conflict abort before register: code=%d reqs=%d err=%s", code, len(*reqs), errOut)
	}

	// Simulate partial failure on 2nd server: newly created 1st server ("docs-http") must be rolled back.
	preExisting = false
	failSecond = true
	code, _, errOut = runCLI(t, "", "app", "import-plugin", pluginDir, "--yes")
	if code != 1 || !strings.Contains(errOut, "rolled back: docs-http") {
		t.Fatalf("expected rollback of docs-http on partial failure: code=%d err=%s removed=%v", code, errOut, removed)
	}
	if len(removed) != 1 || removed[0] != "docs-http" {
		t.Fatalf("expected remove call for docs-http, got: %v", removed)
	}

	// Verify rollbackImportedConnections uses a detached context so cleanup still succeeds
	// even if the parent context is already canceled.
	removed = nil
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	note := rollbackImportedConnections(canceledCtx, NewIPCClient(srv.URL, tok, nil), []string{"docs-http"})
	if note != "rolled back: docs-http" || len(removed) != 1 || removed[0] != "docs-http" {
		t.Fatalf("expected detached rollback to succeed on canceled parent ctx: note=%q removed=%v", note, removed)
	}
}

func TestAppImportPluginEndToEndWithRealCoreStorageAndOwnerAuth(t *testing.T) {
	dataDir := t.TempDir()
	ownerSecret := strings.Repeat("a", 64)
	eng, _, err := core.StartLocal(t.Context(), core.LocalOptions{
		DataDir:    dataDir,
		Standalone: true,
		OwnerToken: ownerSecret,
	})
	if err != nil {
		t.Fatalf("core.StartLocal: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ipcInfo := eng.IPCInfo()
	parsedAddr, err := url.Parse(ipcInfo.Addr)
	if err != nil || parsedAddr.Port() == "" {
		t.Fatalf("parse IPCInfo.Addr %q: %v", ipcInfo.Addr, err)
	}
	ownerEnvVal := parsedAddr.Port() + "." + ownerSecret

	pluginDir := createSamplePluginDir(t, true, true)
	const liveSecret = "ghp_real_core_secret_must_never_hit_bbolt_55555"
	t.Setenv("GITHUB_TOKEN", liveSecret)

	// 1. Without DOROTHY_OWNER_TOKEN in standalone mode (using regular ipc.json bearer token),
	// Core enforces owner_capability_required (403).
	t.Setenv("DOROTHY_ADDR", ipcInfo.Addr)
	t.Setenv("DOROTHY_TOKEN", ipcInfo.Token)
	t.Setenv("DOROTHY_OWNER_TOKEN", "")
	code, _, errOut := runCLI(t, "", "app", "import-plugin", pluginDir, "--yes", "--json")
	if code != 1 || !strings.Contains(errOut, "owner_capability_required") {
		t.Fatalf("expected 403 owner_capability_required without owner token: code=%d err=%s", code, errOut)
	}

	// 2. With DOROTHY_OWNER_TOKEN (via --data-dir local owner discovery), import succeeds cleanly.
	t.Setenv("DOROTHY_ADDR", "")
	t.Setenv("DOROTHY_TOKEN", "")
	t.Setenv("DOROTHY_OWNER_TOKEN", ownerEnvVal)

	code, out, errOut := runCLI(t, "", "--data-dir", dataDir, "app", "import-plugin", pluginDir, "--yes", "--json")
	if code != 0 {
		t.Fatalf("owner import-plugin failed: code=%d out=%s err=%s", code, out, errOut)
	}
	var importOut pluginImportOutput
	if err := json.Unmarshal([]byte(out), &importOut); err != nil {
		t.Fatalf("decode import-plugin json: %v\n%s", err, out)
	}
	if !importOut.Imported || len(importOut.Registered) != 2 || !importOut.HooksIgnored || len(importOut.SkillHints) != 1 {
		t.Fatalf("unexpected import output: %+v", importOut)
	}
	if strings.Contains(out, liveSecret) {
		t.Fatalf("secret leaked in CLI JSON output!")
	}

	// 3. Register a manual connection with identical parameters and verify persisted storage parity.
	manualJSON := `{"name":"github-manual","kind":"mcp","transport":"stdio","ownership":"managed","command":"npx","base_args":["-y","@example/github-mcp"],"credential_refs":[{"env_var":"GITHUB_TOKEN"}],"readback":"mcp_notify","enabled":true}`
	code, _, errOut = runCLI(t, manualJSON, "--data-dir", dataDir, "app", "register", "--json-stdin")
	if code != 0 {
		t.Fatalf("manual register failed: code=%d err=%s", code, errOut)
	}

	// Compare live catalog entries for github-mcp (imported) vs github-manual (manual).
	code, listOut, errOut := runCLI(t, "", "--data-dir", dataDir, "app", "list", "--all")
	if code != 0 {
		t.Fatalf("app list failed: code=%d err=%s", code, errOut)
	}
	var cat model.CapabilityCatalogResponse
	if err := json.Unmarshal([]byte(listOut), &cat); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	var importedHealth, manualHealth *model.CapabilityHealth
	for i := range cat.Connections {
		switch cat.Connections[i].Connection {
		case "github-mcp":
			importedHealth = &cat.Connections[i]
		case "github-manual":
			manualHealth = &cat.Connections[i]
		}
	}
	if importedHealth == nil || manualHealth == nil {
		t.Fatalf("missing connections in catalog: %+v", cat.Connections)
	}
	importedCopy := *importedHealth
	manualCopy := *manualHealth
	importedCopy.Connection = ""
	manualCopy.Connection = ""
	if !reflect.DeepEqual(importedCopy, manualCopy) {
		t.Fatalf("imported connection health differs from manual registration:\nimported=%#v\nmanual=  %#v", importedCopy, manualCopy)
	}
	if len(importedHealth.Credentials) != 1 || importedHealth.Credentials[0].EnvVar != "GITHUB_TOKEN" || !importedHealth.Credentials[0].Present {
		t.Fatalf("expected GITHUB_TOKEN resolved from host env: %+v", importedHealth.Credentials)
	}

	// 4. Verify secret env value NEVER exists anywhere inside Dorothy's data directory (bbolt/files).
	dbBytes, err := os.ReadFile(filepath.Join(dataDir, "dorothy.db"))
	if err != nil {
		t.Fatalf("read dorothy.db: %v", err)
	}
	if bytes.Contains(dbBytes, []byte(liveSecret)) {
		t.Fatalf("CRITICAL: plaintext secret env value was persisted in dorothy.db!")
	}
	if !bytes.Contains(dbBytes, []byte("GITHUB_TOKEN")) {
		t.Fatalf("expected CredentialRef env var name GITHUB_TOKEN to be persisted in dorothy.db")
	}

	// 5. Verify workspace scope binding via --workspace works cleanly with --rename,
	// and --overwrite updates existing connections without conflict.
	code, wsOut, errOut := runCLI(t, "", "--data-dir", dataDir, "--workspace", "ws-proj", "app", "import-plugin", pluginDir, "--yes", "--json", "--rename", "github-mcp=gh-ws,docs-http=docs-ws")
	if code != 0 {
		t.Fatalf("workspace-scoped import failed: code=%d out=%s err=%s", code, wsOut, errOut)
	}
	if !strings.Contains(wsOut, `"workspace": "ws-proj"`) {
		t.Fatalf("expected workspace ws-proj in imported config: %s", wsOut)
	}

	code, _, errOut = runCLI(t, "", "--data-dir", dataDir, "--workspace", "ws-proj", "app", "import-plugin", pluginDir, "--yes", "--overwrite", "--rename", "github-mcp=gh-ws,docs-http=docs-ws")
	if code != 0 {
		t.Fatalf("--overwrite import failed: code=%d err=%s", code, errOut)
	}

	// 6. Verify workspace_out_of_scope returned by Core IPC is surfaced cleanly and aborts import.
	const wsTok = "ws-scope-tok"
	wsSrv, wsReqs := startTestIPCServer(t, wsTok, func(w http.ResponseWriter, r *http.Request, _ recordedReq) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/apps":
			_ = json.NewEncoder(w).Encode(model.CapabilityCatalogResponse{})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/apps/register":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(model.IPCError{
				Code:  "workspace_out_of_scope",
				Error: `registration workspace "ws-other" is outside caller workspace scope`,
			})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	})
	t.Setenv("DOROTHY_ADDR", wsSrv.URL)
	t.Setenv("DOROTHY_TOKEN", wsTok)
	t.Setenv("DOROTHY_OWNER_TOKEN", "")
	code, _, errOut = runCLI(t, "", "--workspace", "ws-other", "app", "import-plugin", pluginDir, "--yes")
	if code != 1 || !strings.Contains(errOut, "workspace_out_of_scope") || len(*wsReqs) != 2 {
		t.Fatalf("expected workspace_out_of_scope rejection: code=%d reqs=%d err=%s", code, len(*wsReqs), errOut)
	}
}
