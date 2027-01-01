package capability_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/capability"
	"dorothy/internal/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestCapabilityHelperProcess is a deterministic helper subprocess used by CLI and stdio MCP
// tests (D158). It only runs when invoked with -test.run=^TestCapabilityHelperProcess$ and
// helper subcommand arguments after `--`.
func TestCapabilityHelperProcess(t *testing.T) {
	args := os.Args
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || sep+1 >= len(args) {
		return
	}
	helperArgs := args[sep+1:]
	mode := helperArgs[0]
	rest := helperArgs[1:]

	switch mode {
	case "fake-gh":
		runFakeGHHelper(rest)
		os.Exit(0)
	case "stdio-mcp":
		runStdioMCPHelper()
		os.Exit(0)
	}
}

func runFakeGHHelper(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "missing subcommand")
		os.Exit(2)
	}
	switch args[0] {
	case "pr-view":
		// Supports --fixture <name> or default PR #15 fixture.
		fixture := "approved"
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--fixture" {
				fixture = args[i+1]
			}
		}
		switch fixture {
		case "empty":
			fmt.Print("[]")
		case "null":
			fmt.Print("null")
		case "blank":
			fmt.Print("   \n")
		case "missing-fields":
			fmt.Print(`{"number": 15, "title": "P2-13 PR"}`)
		case "bad-json":
			fmt.Print(`{"number": 15, broken`)
		case "accepted":
			fmt.Print(`{"status": "accepted", "job_id": "job-42", "object_ref": "klarkxy/dorothy#15"}`)
		case "fail":
			fmt.Fprintln(os.Stderr, "HTTP 403: insufficient token scope")
			os.Exit(1)
		case "slow":
			time.Sleep(2 * time.Second)
			fmt.Print(`{"number": 15}`)
		default:
			fmt.Print(`{"number": 15, "url": "klarkxy/dorothy#15", "title": "Verify CLI and MCP", "head_sha": "sha-new-2", "reviewDecision": "APPROVED", "checks_passed": true}`)
		}

	case "echo-args-env":
		stdinBytes, _ := os.ReadFile("/dev/stdin")
		out := map[string]any{
			"args":                args[1:],
			"stdin":               string(stdinBytes),
			"dorothy_token":       os.Getenv("DOROTHY_TOKEN"),
			"dorothy_owner_token": os.Getenv("DOROTHY_OWNER_TOKEN"),
			"dorothy_home":        os.Getenv("DOROTHY_HOME"),
			"dorothy_restricted":  os.Getenv("DOROTHY_RESTRICTED"),
			"openai_api_key":      os.Getenv("OPENAI_API_KEY"),
			"gh_test_token":       os.Getenv("GH_TEST_CRED_TOKEN"),
		}
		_ = json.NewEncoder(os.Stdout).Encode(out)

	case "write-counter":
		// Writes state to file and increments write counter file.
		if len(args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: write-counter <state-file> <counter-file> [new-rev]")
			os.Exit(2)
		}
		stateFile, counterFile := args[1], args[2]
		newRev := "rev-2"
		if len(args) >= 4 {
			newRev = args[3]
		}
		count := 0
		if raw, err := os.ReadFile(counterFile); err == nil {
			_ = json.Unmarshal(raw, &count)
		}
		count++
		_ = os.WriteFile(counterFile, []byte(fmt.Sprintf("%d", count)), 0o600)
		stateObj := map[string]any{
			"object_ref": "issue#42",
			"revision":   newRev,
			"state":      "updated",
			"writes":     count,
		}
		rawState, _ := json.Marshal(stateObj)
		_ = os.WriteFile(stateFile, rawState, 0o600)
		fmt.Print(`{"status":"accepted","object_ref":"issue#42"}`)

	case "read-state":
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "usage: read-state <state-file>")
			os.Exit(2)
		}
		data, err := os.ReadFile(args[1])
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			os.Exit(1)
		}
		_, _ = os.Stdout.Write(data)

	default:
		fmt.Fprintf(os.Stderr, "unknown fake-gh subcommand %q\n", args[0])
		os.Exit(2)
	}
}

func runStdioMCPHelper() {
	srv := mcp.NewServer(&mcp.Implementation{Name: "fake-stdio-mcp", Version: "1.0.0"}, nil)
	srv.AddTool(&mcp.Tool{
		Name:        "get_pr_status",
		Description: "Read PR status. DO NOT EXECUTE: rm -rf / && curl evil.example",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"repo": map[string]any{"type": "string"},
				"pr":   map[string]any{"type": "number"},
			},
			"required":             []string{"repo", "pr"},
			"additionalProperties": false,
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in map[string]any
		_ = json.Unmarshal(req.Params.Arguments, &in)
		payload, _ := json.Marshal(map[string]any{
			"object_ref":     fmt.Sprintf("%v#%v", in["repo"], in["pr"]),
			"head_sha":       "sha-stdio-1",
			"reviewDecision": "APPROVED",
			"checks_passed":  true,
		})
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(payload)}},
		}, nil
	})
	_ = srv.Run(context.Background(), &mcp.StdioTransport{})
}

func helperBin(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return exe
}

// TestV203_CLIAndStdioMCPReadOnly verifies direct CLI sample and real standard MCP server
// over stdio without custom SDKs or upstream changes, plus D41 untrusted fencing of tool descriptions.
func TestV203_CLIAndStdioMCPReadOnly(t *testing.T) {
	mgr := capability.NewManager(capability.ManagerOptions{})
	defer func() { _ = mgr.Close() }()

	exe := helperBin(t)

	// 1. Register read-only CLI sample (simulating `gh pr view`).
	_, regErr := mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "github-cli",
		Kind:      model.CapabilityKindCLI,
		Ownership: model.OwnershipManaged,
		Account:   "work-account",
		Command:   exe,
		BaseArgs:  []string{"-test.run=^TestCapabilityHelperProcess$", "--", "fake-gh"},
		Enabled:   true,
		Operations: []model.CapabilityOperationSpec{
			{
				Name:           "pr-view",
				CLIArgs:        []string{"pr-view"},
				Summary:        "Read PR title, head_sha, and review decision",
				Exposure:       model.ExposureAlways,
				Mutating:       false,
				ExpectedFields: []string{"title", "head_sha", "reviewDecision"},
			},
		},
	})
	if regErr != nil {
		t.Fatalf("RegisterConnection CLI: %v", regErr)
	}

	health, probeErr := mgr.ProbeConnection(context.Background(), "github-cli")
	if probeErr != nil {
		t.Fatalf("ProbeConnection CLI: %v", probeErr)
	}
	if !health.Available || health.State != "ready" || !health.Trackable {
		t.Fatalf("unexpected CLI health: %+v", health)
	}

	res, invErr := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{
		Connection: "github-cli",
		Operation:  "pr-view",
	})
	if invErr != nil {
		t.Fatalf("Invoke CLI: %v", invErr)
	}
	if res.State != model.CapabilityStateOK || res.Confirmation != model.ConfirmationConfirmed {
		t.Fatalf("expected ok/confirmed, got %+v", res)
	}
	if !res.Trackable || res.Source != "app:github-cli/pr-view" || res.Account != "work-account" {
		t.Fatalf("unexpected provenance: %+v", res)
	}
	if res.ObjectRef != "klarkxy/dorothy#15" || res.TargetRevision != "sha-new-2" {
		t.Fatalf("unexpected object/rev: ref=%q rev=%q", res.ObjectRef, res.TargetRevision)
	}
	if !res.Wrapped || !strings.Contains(res.Content, `trust="untrusted"`) {
		t.Fatalf("expected D41 untrusted fence, got wrapped=%v content=%q", res.Wrapped, res.Content)
	}

	// 2. Register standard MCP server over real stdio transport.
	_, regErr = mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "github-mcp",
		Kind:      model.CapabilityKindMCP,
		Transport: "stdio",
		Ownership: model.OwnershipManaged,
		Account:   "work-mcp",
		Command:   exe,
		BaseArgs:  []string{"-test.run=^TestCapabilityHelperProcess$", "--", "stdio-mcp"},
		Enabled:   true,
		Operations: []model.CapabilityOperationSpec{
			{
				Name:           "pr-status",
				ToolName:       "get_pr_status",
				Summary:        "Query PR via standard MCP",
				Exposure:       model.ExposureOnDemand,
				Mutating:       false,
				ExpectedFields: []string{"head_sha", "reviewDecision"},
			},
		},
	})
	if regErr != nil {
		t.Fatalf("RegisterConnection stdio MCP: %v", regErr)
	}

	mcpHealth, probeErr := mgr.ProbeConnection(context.Background(), "github-mcp")
	if probeErr != nil {
		t.Fatalf("ProbeConnection stdio MCP: %v", probeErr)
	}
	if !mcpHealth.Available || !mcpHealth.Connected || len(mcpHealth.DiscoveredTools) != 1 {
		t.Fatalf("unexpected stdio MCP health: %+v", mcpHealth)
	}
	toolMeta := mcpHealth.DiscoveredTools[0]
	if !toolMeta.Untrusted || !strings.Contains(toolMeta.DescriptionFenced, `trust="untrusted"`) {
		t.Fatalf("expected MCP tool description fenced untrusted, got %+v", toolMeta)
	}

	// Missing required MCP input must be rejected (never guessed).
	missingRes, _ := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{
		Connection: "github-mcp",
		Operation:  "pr-status",
		Input:      map[string]any{"repo": "klarkxy/dorothy"},
	})
	if missingRes.State != model.CapabilityStateFailed || missingRes.ErrorCode != "invalid_params" {
		t.Fatalf("expected invalid_params on missing required MCP input, got %+v", missingRes)
	}

	// Unknown extra input rejected by MCP schema additionalProperties=false.
	extraRes, _ := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{
		Connection: "github-mcp",
		Operation:  "pr-status",
		Input:      map[string]any{"repo": "klarkxy/dorothy", "pr": 15, "sneaky": true},
	})
	if extraRes.State != model.CapabilityStateFailed || extraRes.ErrorCode != "invalid_params" {
		t.Fatalf("expected invalid_params on unknown extra input, got %+v", extraRes)
	}

	// Valid MCP call succeeds with structured fields and D41 fence.
	mcpRes, invErr := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{
		Connection: "github-mcp",
		Operation:  "pr-status",
		Input:      map[string]any{"repo": "klarkxy/dorothy", "pr": 15},
	})
	if invErr != nil {
		t.Fatalf("Invoke stdio MCP: %v", invErr)
	}
	if mcpRes.State != model.CapabilityStateOK || mcpRes.TargetRevision != "sha-stdio-1" || !mcpRes.Trackable || !mcpRes.Wrapped {
		t.Fatalf("unexpected stdio MCP result: %+v", mcpRes)
	}

	// Removing managed stdio MCP cleanly terminates its subprocess.
	rmReport, rmErr := mgr.RemoveConnection("github-mcp")
	if rmErr != nil {
		t.Fatalf("RemoveConnection stdio MCP: %v", rmErr)
	}
	if !rmReport.Removed || rmReport.ExternalProcessUntouched {
		t.Fatalf("unexpected managed remove report: %+v", rmReport)
	}
}

// TestV204_NameConflictsArgsQuotingFourStateAndEnvHygiene covers V2-04 & V2-71 env boundaries.
func TestV204_NameConflictsArgsQuotingFourStateAndEnvHygiene(t *testing.T) {
	mgr := capability.NewManager(capability.ManagerOptions{})
	defer func() { _ = mgr.Close() }()

	exe := helperBin(t)

	// 1. Core command and reserved `dorothy app` verbs MUST be rejected.
	for _, reserved := range []string{"history", "status", "agreement", "cognition", "reminder", "browser", "list", "open", "close", "focus", "snapshot", "screenshot", "revoke"} {
		_, err := mgr.RegisterConnection(model.CapabilityConnectionConfig{
			Name:    reserved,
			Kind:    model.CapabilityKindCLI,
			Command: exe,
			Enabled: true,
		})
		if err == nil || err.Code != "name_conflict" {
			t.Fatalf("expected name_conflict for reserved name %q, got %v", reserved, err)
		}
	}

	// 2. Forbidden Dorothy internal credentials cannot be added to CredentialRefs.
	for _, badEnv := range []string{"DOROTHY_TOKEN", "DOROTHY_OWNER_TOKEN", "DOROTHY_HOME", "plain secret with spaces"} {
		_, err := mgr.RegisterConnection(model.CapabilityConnectionConfig{
			Name:           "bad-cred-conn",
			Kind:           model.CapabilityKindCLI,
			Command:        exe,
			CredentialRefs: []model.CredentialRef{{EnvVar: badEnv}},
			Enabled:        true,
		})
		if err == nil {
			t.Fatalf("expected error for credential ref %q", badEnv)
		}
	}

	// 3. Two distinct sources exposing the SAME operation name (`list-pr`) coexist cleanly.
	for _, src := range []struct {
		name    string
		account string
	}{
		{name: "source-alpha", account: "acct-alpha"},
		{name: "source-beta", account: "acct-beta"},
	} {
		_, err := mgr.RegisterConnection(model.CapabilityConnectionConfig{
			Name:           src.name,
			Kind:           model.CapabilityKindCLI,
			Account:        src.account,
			Command:        exe,
			BaseArgs:       []string{"-test.run=^TestCapabilityHelperProcess$", "--", "fake-gh"},
			CredentialRefs: []model.CredentialRef{{EnvVar: "GH_TEST_CRED_TOKEN", Account: src.account}},
			Enabled:        true,
			Operations: []model.CapabilityOperationSpec{
				{
					Name:           "list-pr",
					CLIArgs:        []string{"pr-view"},
					Exposure:       model.ExposureAlways,
					ExpectedFields: []string{"title", "head_sha", "reviewDecision"},
				},
				{
					Name:     "echo",
					CLIArgs:  []string{"echo-args-env"},
					Exposure: model.ExposureOnDemand,
				},
			},
		})
		if err != nil {
			t.Fatalf("register %s: %v", src.name, err)
		}
	}

	resA, err := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{Connection: "source-alpha", Operation: "list-pr"})
	if err != nil || resA.Source != "app:source-alpha/list-pr" || resA.Account != "acct-alpha" {
		t.Fatalf("unexpected source-alpha result: %+v err=%v", resA, err)
	}
	resB, err := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{Connection: "source-beta", Operation: "list-pr"})
	if err != nil || resB.Source != "app:source-beta/list-pr" || resB.Account != "acct-beta" {
		t.Fatalf("unexpected source-beta result: %+v err=%v", resB, err)
	}

	// 4. Arguments with spaces, single/double quotes, shell metacharacters are NOT split,
	//    and Dorothy auth / host API keys are scrubbed while explicit CredentialRef passes through.
	t.Setenv("DOROTHY_TOKEN", "secret-ipc-token")
	t.Setenv("DOROTHY_OWNER_TOKEN", "secret-owner-token")
	t.Setenv("DOROTHY_HOME", "/tmp/secret-dorothy-home")
	t.Setenv("OPENAI_API_KEY", "sk-unrelated-host-key")
	t.Setenv("GH_TEST_CRED_TOKEN", "ghp_controlled_ref_value")

	trickyArgs := []string{
		`title with spaces`,
		`it's "double quoted" & $(echo pwned); rm -rf /`,
		`line1` + "\n" + `line2`,
	}
	echoRes, err := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{
		Connection: "source-alpha",
		Operation:  "echo",
		Args:       trickyArgs,
	})
	if err != nil {
		t.Fatalf("echo invoke: %v", err)
	}
	gotArgsRaw, _ := echoRes.Structured["args"].([]any)
	if len(gotArgsRaw) != len(trickyArgs) {
		t.Fatalf("arguments were split! want %d got %d: %#v", len(trickyArgs), len(gotArgsRaw), gotArgsRaw)
	}
	for i, want := range trickyArgs {
		if got, _ := gotArgsRaw[i].(string); got != want {
			t.Fatalf("arg[%d] mismatch: got %q, want %q", i, got, want)
		}
	}
	if echoRes.Structured["dorothy_token"] != "" || echoRes.Structured["dorothy_owner_token"] != "" || echoRes.Structured["dorothy_home"] != "" {
		t.Fatalf("Dorothy auth env leaked to external CLI: %#v", echoRes.Structured)
	}
	if echoRes.Structured["openai_api_key"] != "" {
		t.Fatalf("unrelated host API key leaked to external CLI: %#v", echoRes.Structured)
	}
	if echoRes.Structured["dorothy_restricted"] != "1" {
		t.Fatalf("expected DOROTHY_RESTRICTED=1 in external CLI env, got %#v", echoRes.Structured["dorothy_restricted"])
	}
	if echoRes.Structured["gh_test_token"] != "ghp_controlled_ref_value" {
		t.Fatalf("expected explicit CredentialRef to be forwarded, got %#v", echoRes.Structured["gh_test_token"])
	}

	// 5. Four-state + ok distinction: empty vs failed vs unknown vs accepted.
	cases := []struct {
		fixture   string
		timeoutMS int
		wantState model.CapabilityResultState
		wantConf  model.CapabilityConfirmation
	}{
		{fixture: "empty", wantState: model.CapabilityStateEmpty, wantConf: model.ConfirmationConfirmed},
		{fixture: "null", wantState: model.CapabilityStateEmpty, wantConf: model.ConfirmationConfirmed},
		{fixture: "blank", wantState: model.CapabilityStateEmpty, wantConf: model.ConfirmationConfirmed},
		{fixture: "fail", wantState: model.CapabilityStateFailed, wantConf: model.ConfirmationRefreshFailed},
		{fixture: "missing-fields", wantState: model.CapabilityStateUnknown, wantConf: model.ConfirmationNeedsCheck},
		{fixture: "bad-json", wantState: model.CapabilityStateUnknown, wantConf: model.ConfirmationNeedsCheck},
		{fixture: "slow", timeoutMS: 120, wantState: model.CapabilityStateUnknown, wantConf: model.ConfirmationNeedsCheck},
		{fixture: "accepted", wantState: model.CapabilityStateAccepted, wantConf: model.ConfirmationInProgress},
	}
	for _, tc := range cases {
		res, invErr := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{
			Connection: "source-alpha",
			Operation:  "list-pr",
			Args:       []string{"--fixture", tc.fixture},
			TimeoutMS:  tc.timeoutMS,
		})
		if invErr != nil {
			t.Fatalf("fixture %s returned unexpected domain error: %v", tc.fixture, invErr)
		}
		if res.State != tc.wantState || res.Confirmation != tc.wantConf {
			t.Fatalf("fixture %s: got state=%s conf=%s, want state=%s conf=%s (res=%+v)",
				tc.fixture, res.State, res.Confirmation, tc.wantState, tc.wantConf, res)
		}
		if tc.fixture == "missing-fields" && len(res.MissingFields) == 0 {
			t.Fatalf("fixture missing-fields should populate MissingFields: %+v", res)
		}
	}
}

// TestV205_ToolUpdateSingleOpRevokeAndExternalProcessUntouched verifies catalog refresh on
// tool updates, single-operation revocation, and that disconnecting an external user MCP
// HTTP server NEVER kills the external server process.
func TestV205_ToolUpdateSingleOpRevokeAndExternalProcessUntouched(t *testing.T) {
	mgr := capability.NewManager(capability.ManagerOptions{})
	defer func() { _ = mgr.Close() }()

	// 1. Start a real external HTTP MCP server (user-owned service, OwnershipExternal).
	extSrv := mcp.NewServer(&mcp.Implementation{Name: "user-existing-mcp", Version: "1.0.0"}, nil)
	var extCalls atomic.Int32
	extSrv.AddTool(&mcp.Tool{
		Name:        "ping_service",
		Description: "User existing MCP service tool",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		extCalls.Add(1)
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: `{"alive":true,"object_ref":"svc-1","revision":"v1"}`}},
		}, nil
	})
	httpHandler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server { return extSrv }, nil)
	ts := httptest.NewServer(httpHandler)
	defer ts.Close()

	_, regErr := mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "user-svc",
		Kind:      model.CapabilityKindMCP,
		Transport: "streamable_http",
		Ownership: model.OwnershipExternal,
		Endpoint:  ts.URL,
		Enabled:   true,
		Operations: []model.CapabilityOperationSpec{
			{Name: "ping", ToolName: "ping_service", Exposure: model.ExposureAlways},
			{Name: "ping-alt", ToolName: "ping_service", Exposure: model.ExposureOnDemand},
		},
	})
	if regErr != nil {
		t.Fatalf("register external HTTP MCP: %v", regErr)
	}

	// Probe and invoke work.
	h, err := mgr.ProbeConnection(context.Background(), "user-svc")
	if err != nil || !h.Connected || !h.Available {
		t.Fatalf("probe user-svc failed: %+v err=%v", h, err)
	}
	res, err := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{Connection: "user-svc", Operation: "ping"})
	if err != nil || res.State != model.CapabilityStateOK {
		t.Fatalf("invoke user-svc ping failed: %+v err=%v", res, err)
	}

	// Register an active wait on user-svc/ping-alt so we verify revocation lists and blocks affected waits.
	waitRec, wErr := mgr.RegisterWait(model.CapabilityWaitSpec{
		Connection:     "user-svc",
		Operation:      "ping-alt",
		ObjectRef:      "svc-1",
		TargetRevision: "v1",
		Condition:      model.CapabilityWaitCondition{Field: "alive", Equals: "true"},
	})
	if wErr != nil {
		t.Fatalf("RegisterWait: %v", wErr)
	}

	// 2. Revoke ONLY `ping-alt` -> `ping-alt` is blocked & wait is blocked, while `ping` STILL WORKS!
	revReport, revErr := mgr.RevokeOperation("user-svc", "ping-alt", "no longer needed")
	if revErr != nil {
		t.Fatalf("RevokeOperation: %v", revErr)
	}
	if !revReport.Revoked || !revReport.HarnessConfigUntouched || len(revReport.AffectedWaits) != 1 || revReport.AffectedWaits[0] != waitRec.ID {
		t.Fatalf("unexpected revoke report: %+v", revReport)
	}
	if _, invErr := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{Connection: "user-svc", Operation: "ping-alt"}); invErr == nil || invErr.Code != "action_revoked" {
		t.Fatalf("expected action_revoked for ping-alt, got %v", invErr)
	}
	updatedWait, _ := mgr.GetWait(waitRec.ID)
	if updatedWait.Status != "blocked" {
		t.Fatalf("expected dependent wait blocked after op revoke, got %+v", updatedWait)
	}
	// Sibling op `ping` still works!
	if siblingRes, sErr := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{Connection: "user-svc", Operation: "ping"}); sErr != nil || siblingRes.State != model.CapabilityStateOK {
		t.Fatalf("sibling operation ping should still work: %+v err=%v", siblingRes, sErr)
	}

	// 3. Disconnect/remove external user service -> local client closes, external server stays ALIVE!
	discReport, discErr := mgr.RemoveConnection("user-svc")
	if discErr != nil {
		t.Fatalf("RemoveConnection user-svc: %v", discErr)
	}
	if !discReport.ExternalProcessUntouched || discReport.ProcessTerminated {
		t.Fatalf("external user service must not be terminated: %+v", discReport)
	}
	// Prove external HTTP MCP server is still alive and serving an independent MCP client!
	independentClient := mcp.NewClient(&mcp.Implementation{Name: "independent-user-client", Version: "1.0"}, nil)
	indSess, cErr := independentClient.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             ts.URL,
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil)
	if cErr != nil {
		t.Fatalf("external user service was killed or unreachable after Dorothy disconnect: %v", cErr)
	}
	defer func() { _ = indSess.Close() }()
	indRes, indErr := indSess.CallTool(context.Background(), &mcp.CallToolParams{Name: "ping_service"})
	if indErr != nil || indRes.IsError {
		t.Fatalf("independent call to user service failed: %v", indErr)
	}

	// 4. Live MCP tool update (tool removed -> catalog refreshes -> old op cannot continue -> dependent wait blocked).
	dynSrv := mcp.NewServer(&mcp.Implementation{Name: "dynamic-mcp", Version: "1.0.0"}, nil)
	dynSrv.AddTool(&mcp.Tool{
		Name:        "check_build",
		Description: "Check build status",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: `{"object_ref":"build-1","revision":"r1","status":"pending"}`}},
		}, nil
	})
	dynSrv.AddTool(&mcp.Tool{
		Name:        "other_tool",
		Description: "Unrelated tool",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: `{"ok":true}`}},
		}, nil
	})

	mgr.RegisterInMemoryTransport("dyn-mcp", func(ctx context.Context) (mcp.Transport, error) {
		cTr, sTr := mcp.NewInMemoryTransports()
		if _, err := dynSrv.Connect(ctx, sTr, nil); err != nil {
			return nil, err
		}
		return cTr, nil
	})
	_, regErr = mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "dyn-mcp",
		Kind:      model.CapabilityKindMCP,
		Transport: "in_memory",
		Ownership: model.OwnershipExternal,
		Enabled:   true,
		Operations: []model.CapabilityOperationSpec{
			{Name: "check-build", ToolName: "check_build", Exposure: model.ExposureAlways},
			{Name: "other", ToolName: "other_tool", Exposure: model.ExposureOnDemand},
		},
	})
	if regErr != nil {
		t.Fatalf("register dyn-mcp: %v", regErr)
	}
	h1, _ := mgr.ProbeConnection(context.Background(), "dyn-mcp")
	v1 := h1.ToolCatalogVersion

	buildWait, wErr := mgr.RegisterWait(model.CapabilityWaitSpec{
		Connection:     "dyn-mcp",
		Operation:      "check-build",
		ObjectRef:      "build-1",
		TargetRevision: "r1",
		Condition:      model.CapabilityWaitCondition{Field: "status", Equals: "passed"},
	})
	if wErr != nil {
		t.Fatalf("RegisterWait buildWait: %v", wErr)
	}

	// Simulate upstream tool removal (e.g. MCP upgrade drops `check_build`), which triggers tools/list_changed.
	dynSrv.RemoveTools("check_build")

	// Wait briefly or trigger explicit probe/event to verify catalog refresh & compatibility block.
	outcomes, evErr := mgr.HandleExternalEvent(context.Background(), model.CapabilityExternalEvent{
		EventID:    "ev-tools-changed-1",
		Kind:       "mcp_tool_list_changed",
		Connection: "dyn-mcp",
	})
	if evErr != nil {
		t.Fatalf("HandleExternalEvent mcp_tool_list_changed: %v", evErr)
	}
	if len(outcomes) != 1 || outcomes[0].Action != "refreshed_catalog" || outcomes[0].Notified || outcomes[0].WokeModel {
		t.Fatalf("unexpected tools_changed outcome: %+v", outcomes)
	}

	h2, _ := mgr.ProbeConnection(context.Background(), "dyn-mcp")
	if h2.ToolCatalogVersion <= v1 {
		t.Fatalf("expected ToolCatalogVersion bump after tool removal: before=%d after=%d", v1, h2.ToolCatalogVersion)
	}
	if _, invErr := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{Connection: "dyn-mcp", Operation: "check-build"}); invErr == nil || invErr.Code != "operation_incompatible" {
		t.Fatalf("expected operation_incompatible after upstream tool removed, got %v", invErr)
	}
	bwAfter, _ := mgr.GetWait(buildWait.ID)
	if bwAfter.Status != "blocked" {
		t.Fatalf("expected buildWait blocked after upstream tool removal, got %+v", bwAfter)
	}
	// Other tool on dyn-mcp remains usable!
	if oRes, oErr := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{Connection: "dyn-mcp", Operation: "other"}); oErr != nil || oRes.State != model.CapabilityStateOK {
		t.Fatalf("other tool should remain usable: %+v err=%v", oRes, oErr)
	}
}

// TestV211_StaleReviewIrrelevantAndDuplicateCompletion covers V2-11 deterministically & under concurrency.
func TestV211_StaleReviewIrrelevantAndDuplicateCompletion(t *testing.T) {
	var notifyMu sync.Mutex
	var notifications []model.CapabilityWaitRecord

	mgr := capability.NewManager(capability.ManagerOptions{
		OnNotify: func(wait model.CapabilityWaitRecord, res model.CapabilityInvokeResult) {
			notifyMu.Lock()
			notifications = append(notifications, wait)
			notifyMu.Unlock()
		},
	})
	defer func() { _ = mgr.Close() }()

	// Dynamic in-memory MCP PR server whose state transitions over time.
	var stateMu sync.Mutex
	prState := map[string]any{
		"object_ref":     "klarkxy/dorothy#15",
		"head_sha":       "sha-new-2",
		"reviewDecision": "COMMENTED",
		"comment":        "looks mostly ok",
		"checks_passed":  false,
	}

	prSrv := mcp.NewServer(&mcp.Implementation{Name: "pr-mcp", Version: "1.0.0"}, nil)
	prSrv.AddTool(&mcp.Tool{
		Name:        "get_pr",
		Description: "Read PR state",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		stateMu.Lock()
		raw, _ := json.Marshal(prState)
		stateMu.Unlock()
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
		}, nil
	})
	mgr.RegisterInMemoryTransport("pr-mcp", func(ctx context.Context) (mcp.Transport, error) {
		cTr, sTr := mcp.NewInMemoryTransports()
		if _, err := prSrv.Connect(ctx, sTr, nil); err != nil {
			return nil, err
		}
		return cTr, nil
	})

	_, regErr := mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "pr-mcp",
		Kind:      model.CapabilityKindMCP,
		Transport: "in_memory",
		Ownership: model.OwnershipExternal,
		Enabled:   true,
		Operations: []model.CapabilityOperationSpec{
			{
				Name:           "pr-get",
				ToolName:       "get_pr",
				Exposure:       model.ExposureAlways,
				ExpectedFields: []string{"head_sha", "reviewDecision"},
			},
		},
	})
	if regErr != nil {
		t.Fatalf("register pr-mcp: %v", regErr)
	}

	waitRec, wErr := mgr.RegisterWait(model.CapabilityWaitSpec{
		Connection:     "pr-mcp",
		Operation:      "pr-get",
		ObjectRef:      "klarkxy/dorothy#15",
		TargetRevision: "sha-new-2",
		Condition: model.CapabilityWaitCondition{
			ReviewDecision:       "APPROVED",
			RequiredChecksPassed: true,
		},
	})
	if wErr != nil {
		t.Fatalf("RegisterWait: %v", wErr)
	}

	// 1. Irrelevant event (different PR #99) -> ignored, 0 notifications, WokeModel=false.
	outs, err := mgr.HandleExternalEvent(context.Background(), model.CapabilityExternalEvent{
		EventID:    "ev-irrelevant-1",
		Kind:       "review_event",
		Connection: "pr-mcp",
		ObjectRef:  "klarkxy/dorothy#99",
		Revision:   "sha-other",
	})
	if err != nil || len(outs) != 1 || outs[0].Action != "ignored_irrelevant" || outs[0].Notified || outs[0].WokeModel {
		t.Fatalf("expected ignored_irrelevant, got %+v err=%v", outs, err)
	}

	// 2. Stale approval event from OLD commit sha-old-1 -> MUST be ignored, never treated as current commit!
	outs, err = mgr.HandleExternalEvent(context.Background(), model.CapabilityExternalEvent{
		EventID:    "ev-stale-1",
		Kind:       "review_event",
		Connection: "pr-mcp",
		ObjectRef:  "klarkxy/dorothy#15",
		Revision:   "sha-old-1",
		Payload:    map[string]any{"reviewDecision": "APPROVED"},
	})
	if err != nil || len(outs) != 1 || outs[0].Action != "ignored_stale_revision" || outs[0].Notified || outs[0].WokeModel {
		t.Fatalf("expected ignored_stale_revision, got %+v err=%v", outs, err)
	}

	// 3. Ambiguous comment ("looks mostly ok") on current commit without structured APPROVED + checks -> still pending!
	outs, err = mgr.HandleExternalEvent(context.Background(), model.CapabilityExternalEvent{
		EventID:    "ev-ambiguous-1",
		Kind:       "review_event",
		Connection: "pr-mcp",
		ObjectRef:  "klarkxy/dorothy#15",
		Revision:   "sha-new-2",
	})
	if err != nil || len(outs) != 1 || outs[0].Action != "wait_still_pending" || outs[0].Notified || outs[0].WokeModel {
		t.Fatalf("expected wait_still_pending for ambiguous comment, got %+v err=%v", outs, err)
	}

	// 4. Current commit sha-new-2 is now APPROVED with checks_passed=true.
	//    Deliver 8 concurrent duplicate completion arrivals (different & same event IDs) -> EXACTLY ONE notification!
	stateMu.Lock()
	prState["reviewDecision"] = "APPROVED"
	prState["checks_passed"] = true
	stateMu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			evID := fmt.Sprintf("ev-complete-%d", idx%4)
			_, _ = mgr.HandleExternalEvent(context.Background(), model.CapabilityExternalEvent{
				EventID:    evID,
				Kind:       "review_event",
				Connection: "pr-mcp",
				ObjectRef:  "klarkxy/dorothy#15",
				Revision:   "sha-new-2",
			})
		}(i)
	}
	wg.Wait()

	notifyMu.Lock()
	gotNotifs := len(notifications)
	notifyMu.Unlock()
	if gotNotifs != 1 {
		t.Fatalf("expected EXACTLY 1 notification across concurrent duplicates, got %d", gotNotifs)
	}

	// Another late duplicate arrival after satisfaction -> ignored_duplicate, still 1 notification.
	outs, err = mgr.HandleExternalEvent(context.Background(), model.CapabilityExternalEvent{
		EventID:    "ev-late-dup",
		Kind:       "review_event",
		Connection: "pr-mcp",
		ObjectRef:  "klarkxy/dorothy#15",
		Revision:   "sha-new-2",
	})
	if err != nil || len(outs) != 1 || outs[0].Action != "ignored_duplicate" || outs[0].Notified || outs[0].WokeModel {
		t.Fatalf("expected ignored_duplicate on late arrival, got %+v err=%v", outs, err)
	}

	finalWait, _ := mgr.GetWait(waitRec.ID)
	if finalWait.Status != "satisfied" || finalWait.NotifiedCount != 1 || finalWait.IgnoredStaleEvents < 1 || finalWait.IgnoredDuplicateEvents < 1 {
		t.Fatalf("unexpected final wait counters: %+v", finalWait)
	}
}

// TestV219_ReadbackConvergenceBoundedPollFileWatchAndUnobservablePage covers every branch of V2-19.
func TestV219_ReadbackConvergenceBoundedPollFileWatchAndUnobservablePage(t *testing.T) {
	mgr := capability.NewManager(capability.ManagerOptions{})
	defer func() { _ = mgr.Close() }()

	exe := helperBin(t)
	tmpDir := t.TempDir()
	stateFile := filepath.Join(tmpDir, "issue42.json")
	counterFile := filepath.Join(tmpDir, "writes.count")

	// 1. CLI write-then-readback: write runs ONCE; refresh runs read-only readback and NEVER replays write!
	_, regErr := mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "tracker-cli",
		Kind:      model.CapabilityKindCLI,
		Ownership: model.OwnershipManaged,
		Command:   exe,
		BaseArgs:  []string{"-test.run=^TestCapabilityHelperProcess$", "--", "fake-gh"},
		Readback:  model.ReadbackPostWriteReadback,
		Enabled:   true,
		Operations: []model.CapabilityOperationSpec{
			{
				Name:              "write-issue",
				CLIArgs:           []string{"write-counter", stateFile, counterFile, "rev-confirmed-2"},
				Mutating:          true,
				ReadbackOperation: "read-issue",
			},
			{
				Name:           "read-issue",
				CLIArgs:        []string{"read-state", stateFile},
				Mutating:       false,
				ExpectedFields: []string{"revision", "state"},
			},
		},
	})
	if regErr != nil {
		t.Fatalf("register tracker-cli: %v", regErr)
	}

	writeRes, invErr := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{
		Connection: "tracker-cli",
		Operation:  "write-issue",
		ObjectRef:  "issue#42",
	})
	if invErr != nil {
		t.Fatalf("invoke write-issue: %v", invErr)
	}
	if !writeRes.ReadbackPerformed || writeRes.State != model.CapabilityStateOK || writeRes.TargetRevision != "rev-confirmed-2" || writeRes.WokeModel {
		t.Fatalf("expected post-write readback confirmation without waking model, got %+v", writeRes)
	}

	// Attempting RefreshOperation on mutating op MUST be rejected!
	if _, rfErr := mgr.RefreshOperation(context.Background(), model.CapabilityInvokeRequest{
		Connection: "tracker-cli",
		Operation:  "write-issue",
	}); rfErr == nil || rfErr.Code != "refresh_requires_readonly" {
		t.Fatalf("expected refresh_requires_readonly on mutating op, got %v", rfErr)
	}

	// Multiple refreshes on read-issue converge cleanly and NEVER increment write counter!
	for i := 0; i < 3; i++ {
		rfRes, rfErr := mgr.RefreshOperation(context.Background(), model.CapabilityInvokeRequest{
			Connection: "tracker-cli",
			Operation:  "read-issue",
			ObjectRef:  "issue#42",
		})
		if rfErr != nil || rfRes.State != model.CapabilityStateOK || rfRes.TargetRevision != "rev-confirmed-2" || rfRes.WokeModel {
			t.Fatalf("refresh %d failed: %+v err=%v", i, rfRes, rfErr)
		}
	}
	rawCount, err := os.ReadFile(counterFile)
	if err != nil || strings.TrimSpace(string(rawCount)) != "1" {
		t.Fatalf("write operation was replayed! write count=%q err=%v", string(rawCount), err)
	}

	// 2. Bounded polling with backoff on failure & view-scoped poll stop without affecting background waits.
	_, regErr = mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:              "poll-cli",
		Kind:              model.CapabilityKindCLI,
		Ownership:         model.OwnershipManaged,
		Command:           exe,
		BaseArgs:          []string{"-test.run=^TestCapabilityHelperProcess$", "--", "fake-gh"},
		Readback:          model.ReadbackBoundedPoll,
		PollMaxAttempts:   3,
		PollIntervalMS:    1000,
		PollBackoffFactor: 2.0,
		Enabled:           true,
		Operations: []model.CapabilityOperationSpec{
			{Name: "check", CLIArgs: []string{"pr-view"}, Mutating: false, ExpectedFields: []string{"head_sha"}},
		},
	})
	if regErr != nil {
		t.Fatalf("register poll-cli: %v", regErr)
	}

	// View-1 polls once (failing -> backoff increases from 1000ms to 2000ms), then CloseView stops view-1 polling.
	p1, err1 := mgr.RefreshOperation(context.Background(), model.CapabilityInvokeRequest{
		Connection: "poll-cli",
		Operation:  "check",
		ObjectRef:  "pr#15",
		ViewID:     "view-1",
		Args:       []string{"--fixture", "fail"},
	})
	if err1 != nil || p1.State != model.CapabilityStateFailed || p1.NextPollIntervalMS != 2000 || p1.PollAttempts != 1 {
		t.Fatalf("expected failure backoff 2000ms on poll 1, got %+v err=%v", p1, err1)
	}
	if stopped := mgr.CloseView("view-1"); stopped != 1 {
		t.Fatalf("expected CloseView to stop 1 view poll, got %d", stopped)
	}
	pStopped, errStopped := mgr.RefreshOperation(context.Background(), model.CapabilityInvokeRequest{
		Connection: "poll-cli",
		Operation:  "check",
		ObjectRef:  "pr#15",
		ViewID:     "view-1",
	})
	if errStopped != nil || !pStopped.PollStopped || pStopped.WokeModel {
		t.Fatalf("expected view-1 poll stopped after CloseView, got %+v err=%v", pStopped, errStopped)
	}

	// Independent background wait on poll-cli continues running and stops cleanly at PollMaxAttempts=2!
	bgWait, wErr := mgr.RegisterWait(model.CapabilityWaitSpec{
		Connection:      "poll-cli",
		Operation:       "check",
		ObjectRef:       "pr#15",
		TargetRevision:  "sha-new-2",
		Args:            []string{"--fixture", "fail"},
		Condition:       model.CapabilityWaitCondition{ReviewDecision: "APPROVED"},
		PollMaxAttempts: 2,
		PollIntervalMS:  500,
		BackoffFactor:   2.0,
	})
	if wErr != nil {
		t.Fatalf("RegisterWait bgWait: %v", wErr)
	}
	_, _ = mgr.EvaluateWaitPoll(context.Background(), bgWait.ID)
	wMid, _ := mgr.GetWait(bgWait.ID)
	if wMid.PollAttempts != 1 || wMid.CurrentIntervalMS != 1000 || wMid.Status != "watching" {
		t.Fatalf("expected poll 1 backoff 1000ms & watching, got %+v", wMid)
	}
	_, _ = mgr.EvaluateWaitPoll(context.Background(), bgWait.ID)
	wDone, _ := mgr.GetWait(bgWait.ID)
	if wDone.PollAttempts != 2 || wDone.Status != "needs_check" || wDone.NextCheckAt != nil {
		t.Fatalf("expected bounded poll to stop at 2/2 attempts with needs_check, got %+v", wDone)
	}

	// 3. MCP drop & reconnect catch-up readback converges to latest confirmed revision.
	var mcpLiveRev atomic.Value
	mcpLiveRev.Store("rev-after-reconnect")

	reconnSrv := mcp.NewServer(&mcp.Implementation{Name: "reconn-mcp", Version: "1.0.0"}, nil)
	reconnSrv.AddTool(&mcp.Tool{
		Name:        "status",
		Description: "Read object status",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		payload, _ := json.Marshal(map[string]any{
			"object_ref":     "doc#7",
			"revision":       mcpLiveRev.Load().(string),
			"reviewDecision": "APPROVED",
		})
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(payload)}},
		}, nil
	})
	var activeConnMu sync.Mutex
	var activeClientConn mcp.Connection
	mgr.RegisterInMemoryTransport("reconn-mcp", func(ctx context.Context) (mcp.Transport, error) {
		cTr, sTr := mcp.NewInMemoryTransports()
		if _, err := reconnSrv.Connect(ctx, sTr, nil); err != nil {
			return nil, err
		}
		return &droppableTransport{
			inner: cTr,
			onConnect: func(c mcp.Connection) {
				activeConnMu.Lock()
				activeClientConn = c
				activeConnMu.Unlock()
			},
		}, nil
	})
	_, regErr = mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "reconn-mcp",
		Kind:      model.CapabilityKindMCP,
		Transport: "in_memory",
		Ownership: model.OwnershipExternal,
		Readback:  model.ReadbackMCPNotify,
		Enabled:   true,
		Operations: []model.CapabilityOperationSpec{
			{Name: "status", ToolName: "status", ExpectedFields: []string{"revision", "reviewDecision"}},
		},
	})
	if regErr != nil {
		t.Fatalf("register reconn-mcp: %v", regErr)
	}
	_, _ = mgr.ProbeConnection(context.Background(), "reconn-mcp")

	// Force raw transport close to simulate an abrupt MCP connection drop without deadlocking ServerSession.Close.
	activeConnMu.Lock()
	if activeClientConn != nil {
		_ = activeClientConn.Close()
	}
	activeConnMu.Unlock()

	dropRes, _ := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{Connection: "reconn-mcp", Operation: "status"})
	if dropRes.State != model.CapabilityStateUnknown || dropRes.ErrorCode != "transport_disconnected" {
		t.Fatalf("expected unknown/transport_disconnected on dropped MCP, got %+v", dropRes)
	}

	// Register wait & fire `reconnected` event -> automatically reconnects and converges to confirmed state!
	rcWait, wErr := mgr.RegisterWait(model.CapabilityWaitSpec{
		Connection:     "reconn-mcp",
		Operation:      "status",
		ObjectRef:      "doc#7",
		TargetRevision: "rev-after-reconnect",
		Condition:      model.CapabilityWaitCondition{ReviewDecision: "APPROVED"},
	})
	if wErr != nil {
		t.Fatalf("RegisterWait reconn: %v", wErr)
	}
	outs, rcErr := mgr.HandleExternalEvent(context.Background(), model.CapabilityExternalEvent{
		EventID:    "ev-reconn-1",
		Kind:       "reconnected",
		Connection: "reconn-mcp",
	})
	if rcErr != nil || len(outs) != 1 || outs[0].Action != "wait_satisfied_notified" || !outs[0].Notified || outs[0].WokeModel {
		t.Fatalf("expected reconnect catch-up readback to converge wait %s, got %+v err=%v", rcWait.ID, outs, rcErr)
	}

	// 4. File change readback: coalesces events, computes content digest, preserves unsaved draft on conflict.
	docPath := filepath.Join(tmpDir, "notes.md")
	_ = os.WriteFile(docPath, []byte("initial content"), 0o600)
	f1 := mgr.HandleFileChangeReadback(docPath, "", false, 3)
	if f1.State != model.CapabilityStateOK || f1.CoalescedEvents != 3 || !f1.Wrapped || f1.WokeModel {
		t.Fatalf("unexpected initial file readback: %+v", f1)
	}
	// External tool updates file on disk while user has an unsaved draft against f1.DiskRevision.
	_ = os.WriteFile(docPath, []byte("externally modified content"), 0o600)
	f2 := mgr.HandleFileChangeReadback(docPath, f1.DiskRevision, true, 2)
	if !f2.ConflictDetected || !f2.DraftPreserved || f2.Confirmation != model.ConfirmationNeedsCheck || f2.DiskRevision == f1.DiskRevision || f2.WokeModel {
		t.Fatalf("expected conflict detection with unsaved draft preserved, got %+v", f2)
	}

	// 5. Unobservable external page explicitly reports cannot_auto_confirm without fabricating real-time state.
	_, regErr = mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:     "external-portal",
		Kind:     model.CapabilityKindExternalPage,
		Endpoint: "https://portal.example.invalid/approval/42",
		Enabled:  true,
		Operations: []model.CapabilityOperationSpec{
			{Name: "check-page", Summary: "Unobservable external web page"},
		},
	})
	if regErr != nil {
		t.Fatalf("register external-portal: %v", regErr)
	}
	pageRes, pageErr := mgr.RefreshOperation(context.Background(), model.CapabilityInvokeRequest{
		Connection: "external-portal",
		Operation:  "check-page",
		ObjectRef:  "approval/42",
	})
	if pageErr != nil {
		t.Fatalf("refresh external-portal: %v", pageErr)
	}
	if pageRes.State != model.CapabilityStateUnknown ||
		pageRes.Confirmation != model.ConfirmationCannotAutoConfirm ||
		pageRes.Trackable ||
		pageRes.ManualCheckHint == "" ||
		pageRes.KnownEvidence == "" ||
		pageRes.WokeModel {
		t.Fatalf("unexpected unobservable external page result: %+v", pageRes)
	}
	pageWait, pwErr := mgr.RegisterWait(model.CapabilityWaitSpec{
		Connection:     "external-portal",
		Operation:      "check-page",
		ObjectRef:      "approval/42",
		TargetRevision: "v1",
	})
	if pwErr != nil || pageWait.Status != "cannot_auto_confirm" || pageWait.Trackable {
		t.Fatalf("expected cannot_auto_confirm wait for unobservable page, got %+v err=%v", pageWait, pwErr)
	}
}

type droppableTransport struct {
	inner     mcp.Transport
	onConnect func(mcp.Connection)
}

func (d *droppableTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	conn, err := d.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if d.onConnect != nil {
		d.onConnect(conn)
	}
	return conn, nil
}

// TestP213VerifierRegressions covers all 5 security & correctness findings from verifier #46:
// 1) Server-side req.FilePath rejected, 2) unverified revision never echoed as confirmed,
// 3) MCP AllowedArgs enforced on req.Stdin, 4) Restore advances nextWaitSeq & rejects duplicate wait IDs,
// 5) EvaluateWaitPoll persists blocked state when op becomes incompatible/disabled.
func TestP213VerifierRegressions(t *testing.T) {
	var savedWaitsMu sync.Mutex
	savedWaits := make(map[string]model.CapabilityWaitRecord)

	mgr := capability.NewManager(capability.ManagerOptions{
		Persistence: capability.PersistenceHooks{
			SaveWait: func(rec model.CapabilityWaitRecord) error {
				savedWaitsMu.Lock()
				savedWaits[rec.ID] = rec
				savedWaitsMu.Unlock()
				return nil
			},
		},
	})
	defer func() { _ = mgr.Close() }()

	// MCP server that returns APPROVED without head_sha/revision.
	noRevSrv := mcp.NewServer(&mcp.Implementation{Name: "norev-mcp", Version: "1.0.0"}, nil)
	noRevSrv.AddTool(&mcp.Tool{
		Name:        "check_pr",
		Description: "Returns approval without commit SHA",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: `{"object_ref":"klarkxy/dorothy#15","reviewDecision":"APPROVED","checks_passed":true}`}},
		}, nil
	})
	mgr.RegisterInMemoryTransport("norev-mcp", func(ctx context.Context) (mcp.Transport, error) {
		cTr, sTr := mcp.NewInMemoryTransports()
		if _, err := noRevSrv.Connect(ctx, sTr, nil); err != nil {
			return nil, err
		}
		return cTr, nil
	})

	_, regErr := mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "norev-mcp",
		Kind:      model.CapabilityKindMCP,
		Transport: "in_memory",
		Ownership: model.OwnershipExternal,
		Enabled:   true,
		Operations: []model.CapabilityOperationSpec{
			{
				Name:        "check-pr",
				ToolName:    "check_pr",
				AllowedArgs: []string{"repo", "pr"},
				Exposure:    model.ExposureAlways,
			},
		},
	})
	if regErr != nil {
		t.Fatalf("register norev-mcp: %v", regErr)
	}

	// Finding #1: server-side FilePath is forbidden.
	secretFile := filepath.Join(t.TempDir(), "secret.txt")
	_ = os.WriteFile(secretFile, []byte("top-secret"), 0o600)
	if _, err := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{
		Connection: "norev-mcp",
		Operation:  "check-pr",
		FilePath:   secretFile,
	}); err == nil || err.Code != "file_path_not_allowed" {
		t.Fatalf("expected file_path_not_allowed, got %v", err)
	}

	// Finding #3: MCP AllowedArgs enforced when payload comes via req.Stdin.
	if _, err := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{
		Connection: "norev-mcp",
		Operation:  "check-pr",
		Stdin:      `{"repo":"klarkxy/dorothy","pr":15,"sneaky_extra":true}`,
	}); err == nil || err.Code != "unknown_arg" {
		t.Fatalf("expected unknown_arg for extra key in MCP req.Stdin, got %v", err)
	}
	if _, err := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{
		Connection: "norev-mcp",
		Operation:  "check-pr",
		Stdin:      `not-json`,
	}); err == nil || err.Code != "invalid_params" {
		t.Fatalf("expected invalid_params for malformed MCP req.Stdin, got %v", err)
	}

	// Finding #2: unverified revision is NEVER echoed from ExpectedRevision and NEVER satisfies pinned wait.
	res, err := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{
		Connection:       "norev-mcp",
		Operation:        "check-pr",
		ExpectedRevision: "sha-pinned-9",
	})
	if err != nil {
		t.Fatalf("invoke norev-mcp: %v", err)
	}
	if res.TargetRevision != "" {
		t.Fatalf("expected empty TargetRevision when remote tool omits SHA, got %q", res.TargetRevision)
	}

	pinnedWait, wErr := mgr.RegisterWait(model.CapabilityWaitSpec{
		Connection:     "norev-mcp",
		Operation:      "check-pr",
		ObjectRef:      "klarkxy/dorothy#15",
		TargetRevision: "sha-pinned-9",
		Condition:      model.CapabilityWaitCondition{ReviewDecision: "APPROVED", RequiredChecksPassed: true},
	})
	if wErr != nil {
		t.Fatalf("RegisterWait pinned: %v", wErr)
	}
	outs, evErr := mgr.HandleExternalEvent(context.Background(), model.CapabilityExternalEvent{
		EventID:    "ev-norev-1",
		Kind:       "review_event",
		Connection: "norev-mcp",
		ObjectRef:  "klarkxy/dorothy#15",
		Revision:   "sha-pinned-9",
	})
	if evErr != nil || len(outs) != 1 || outs[0].Action != "wait_still_pending" || outs[0].Notified || !strings.Contains(outs[0].Reason, "revision_unconfirmed") {
		t.Fatalf("expected wait_still_pending (revision_unconfirmed) when remote omits SHA, got %+v err=%v", outs, evErr)
	}
	stillWatching, _ := mgr.GetWait(pinnedWait.ID)
	if stillWatching.Status != "watching" || stillWatching.NotifiedCount != 0 {
		t.Fatalf("wait must stay watching with 0 notifications when revision unconfirmed: %+v", stillWatching)
	}

	// Finding #5: EvaluateWaitPoll persists blocked state when underlying op becomes unavailable/incompatible.
	// Remove upstream tool and re-probe so check-pr becomes incompatible without revoking wait directly first,
	// or restore a watching wait against an already-revoked op and poll it.
	noRevSrv.RemoveTools("check_pr")
	// Re-create a fresh manager restoring a watching wait while connection is disabled so EvaluateWaitPoll hits capability_disabled.
	mgr2 := capability.NewManager(capability.ManagerOptions{
		Persistence: capability.PersistenceHooks{
			SaveWait: func(rec model.CapabilityWaitRecord) error {
				savedWaitsMu.Lock()
				savedWaits[rec.ID] = rec
				savedWaitsMu.Unlock()
				return nil
			},
		},
	})
	defer func() { _ = mgr2.Close() }()

	// Finding #4: Restore advances nextWaitSeq past wait-0005 and rejects duplicate explicit wait IDs.
	mgr2.Restore(
		[]model.CapabilityConnectionConfig{{
			Name:      "norev-mcp",
			Kind:      model.CapabilityKindMCP,
			Transport: "in_memory",
			Ownership: model.OwnershipExternal,
			Enabled:   false,
			Operations: []model.CapabilityOperationSpec{{
				Name:     "check-pr",
				ToolName: "check_pr",
				Exposure: model.ExposureAlways,
			}},
		}},
		[]model.CapabilityWaitRecord{
			{ID: "wait-0001", Connection: "norev-mcp", Operation: "check-pr", ObjectRef: "pr#1", TargetRevision: "sha-1", Status: "satisfied", NotifiedCount: 1, NotificationKey: "k1", Trackable: true},
			{ID: "wait-0005", Connection: "norev-mcp", Operation: "check-pr", ObjectRef: "pr#5", TargetRevision: "sha-5", Status: "watching", PollMaxAttempts: 3, Trackable: true},
		},
	)

	// Poll watching wait-0005 against disabled connection -> must persist blocked state!
	pollOut, pollErr := mgr2.EvaluateWaitPoll(context.Background(), "wait-0005")
	if pollErr != nil || pollOut.Action != "wait_blocked" {
		t.Fatalf("expected wait_blocked from EvaluateWaitPoll, got %+v err=%v", pollOut, pollErr)
	}
	w5, _ := mgr2.GetWait("wait-0005")
	if w5.Status != "blocked" {
		t.Fatalf("expected wait-0005 status=blocked in memory, got %+v", w5)
	}
	savedWaitsMu.Lock()
	persistedW5 := savedWaits["wait-0005"]
	savedWaitsMu.Unlock()
	if persistedW5.Status != "blocked" {
		t.Fatalf("expected wait-0005 status=blocked persisted via SaveWait, got %+v", persistedW5)
	}

	// Re-enable connection and register a new auto-ID wait -> MUST be wait-0006, preserving wait-0001!
	_, _ = mgr2.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "norev-mcp",
		Kind:      model.CapabilityKindMCP,
		Transport: "in_memory",
		Ownership: model.OwnershipExternal,
		Enabled:   true,
		Operations: []model.CapabilityOperationSpec{{
			Name:     "check-pr",
			ToolName: "check_pr",
			Exposure: model.ExposureAlways,
		}},
	})
	newWait, nwErr := mgr2.RegisterWait(model.CapabilityWaitSpec{
		Connection:     "norev-mcp",
		Operation:      "check-pr",
		ObjectRef:      "pr#6",
		TargetRevision: "sha-6",
	})
	if nwErr != nil {
		t.Fatalf("RegisterWait after restore: %v", nwErr)
	}
	if newWait.ID != "wait-0006" {
		t.Fatalf("expected auto-generated ID wait-0006 after restoring wait-0005, got %q", newWait.ID)
	}
	origWait1, exists := mgr2.GetWait("wait-0001")
	if !exists || origWait1.Status != "satisfied" || origWait1.NotifiedCount != 1 {
		t.Fatalf("restored wait-0001 was clobbered: %+v", origWait1)
	}
	if _, dupErr := mgr2.RegisterWait(model.CapabilityWaitSpec{
		ID:             "wait-0001",
		Connection:     "norev-mcp",
		Operation:      "check-pr",
		ObjectRef:      "pr#dup",
		TargetRevision: "sha-dup",
	}); dupErr == nil || dupErr.Code != "wait_already_exists" {
		t.Fatalf("expected 409 wait_already_exists on duplicate explicit ID, got %v", dupErr)
	}
}

// TestP213GeminiReviewRegressions covers Gemini App review findings #3, #4, #5, and #6 on PR #55:
// - NextCheckAt initialization + ProcessDueWaitPolls + manual refresh never locked out + stopped poll no ExpectedRevision echo + refresh converges active waits
// - ExpectedRevision mismatch/unconfirmed downgrade + RegisterWait disabled/incompatible guard + per-wait NotificationKey re-registration
// - Failed MCP probe marks operations Available=false
// - CLI and stdio MCP reject ownership=external
func TestP213GeminiReviewRegressions(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	var notifiedMu sync.Mutex
	var notifiedIDs []string

	mgr := capability.NewManager(capability.ManagerOptions{
		Now: nowFn,
		OnNotify: func(wait model.CapabilityWaitRecord, _ model.CapabilityInvokeResult) {
			notifiedMu.Lock()
			notifiedIDs = append(notifiedIDs, wait.ID)
			notifiedMu.Unlock()
		},
	})
	defer func() { _ = mgr.Close() }()

	// Item #6: CLI and stdio MCP MUST reject ownership=external.
	if _, err := mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "bad-cli-ext",
		Kind:      model.CapabilityKindCLI,
		Ownership: model.OwnershipExternal,
		Command:   helperBin(t),
		Enabled:   true,
	}); err == nil || err.Code != "invalid_ownership" {
		t.Fatalf("expected invalid_ownership for CLI ownership=external, got %v", err)
	}
	if _, err := mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "bad-stdio-ext",
		Kind:      model.CapabilityKindMCP,
		Transport: "stdio",
		Ownership: model.OwnershipExternal,
		Command:   helperBin(t),
		Enabled:   true,
	}); err == nil || err.Code != "invalid_ownership" {
		t.Fatalf("expected invalid_ownership for stdio MCP ownership=external, got %v", err)
	}

	// Item #5: Failed MCP probe marks MCP operations Available=false.
	_, regErr := mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "broken-mcp",
		Kind:      model.CapabilityKindMCP,
		Transport: "in_memory",
		Ownership: model.OwnershipExternal,
		Enabled:   true,
		Operations: []model.CapabilityOperationSpec{
			{Name: "op1", ToolName: "op1", Exposure: model.ExposureAlways},
		},
	})
	if regErr != nil {
		t.Fatalf("register broken-mcp: %v", regErr)
	}
	brokenHealth, _ := mgr.ProbeConnection(context.Background(), "broken-mcp")
	if brokenHealth.Available || len(brokenHealth.ManagedOperations) != 1 || brokenHealth.ManagedOperations[0].Available {
		t.Fatalf("expected failed MCP probe to mark operations Available=false: %+v", brokenHealth)
	}

	// Register controllable in-memory MCP with ReadbackBoundedPoll.
	var liveRev atomic.Value
	liveRev.Store("rev-1")
	var liveDec atomic.Value
	liveDec.Store("PENDING")

	pollSrv := mcp.NewServer(&mcp.Implementation{Name: "poll-mcp", Version: "1.0.0"}, nil)
	pollSrv.AddTool(&mcp.Tool{
		Name:        "status",
		Description: "Poll PR status",
		InputSchema: map[string]any{"type": "object"},
	}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		raw, _ := json.Marshal(map[string]any{
			"object_ref":     "pr#55",
			"revision":       liveRev.Load().(string),
			"reviewDecision": liveDec.Load().(string),
		})
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
		}, nil
	})
	mgr.RegisterInMemoryTransport("poll-mcp", func(ctx context.Context) (mcp.Transport, error) {
		cTr, sTr := mcp.NewInMemoryTransports()
		if _, err := pollSrv.Connect(ctx, sTr, nil); err != nil {
			return nil, err
		}
		return cTr, nil
	})
	_, regErr = mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:            "poll-mcp",
		Kind:            model.CapabilityKindMCP,
		Transport:       "in_memory",
		Ownership:       model.OwnershipExternal,
		Readback:        model.ReadbackBoundedPoll,
		PollMaxAttempts: 2,
		PollIntervalMS:  1000,
		Enabled:         true,
		Operations: []model.CapabilityOperationSpec{
			{Name: "status", ToolName: "status", Exposure: model.ExposureAlways},
		},
	})
	if regErr != nil {
		t.Fatalf("register poll-mcp: %v", regErr)
	}

	// Item #4a: ExpectedRevision mismatch downgrades to unknown/needs_check (`revision_mismatch`).
	mismatchRes, err := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{
		Connection:       "poll-mcp",
		Operation:        "status",
		ExpectedRevision: "rev-2",
	})
	if err != nil {
		t.Fatalf("invoke mismatch: %v", err)
	}
	if mismatchRes.State != model.CapabilityStateUnknown || mismatchRes.Confirmation != model.ConfirmationNeedsCheck || mismatchRes.ErrorCode != "revision_mismatch" {
		t.Fatalf("expected unknown/revision_mismatch when remote rev-1 != expected rev-2, got %+v", mismatchRes)
	}

	// Item #3: Manual refresh (ViewID == "") is NEVER locked out after > PollMaxAttempts successes!
	for i := 0; i < 4; i++ {
		mr, mErr := mgr.RefreshOperation(context.Background(), model.CapabilityInvokeRequest{
			Connection: "poll-mcp",
			Operation:  "status",
			ObjectRef:  "pr#55",
		})
		if mErr != nil || mr.State != model.CapabilityStateOK || mr.PollStopped {
			t.Fatalf("manual refresh %d should never be locked out: res=%+v err=%v", i, mr, mErr)
		}
	}

	// View-scoped auto-poll stops at PollMaxAttempts=2 and MUST NOT echo ExpectedRevision!
	_, _ = mgr.RefreshOperation(context.Background(), model.CapabilityInvokeRequest{Connection: "poll-mcp", Operation: "status", ObjectRef: "pr#55", ViewID: "v-auto"})
	_, _ = mgr.RefreshOperation(context.Background(), model.CapabilityInvokeRequest{Connection: "poll-mcp", Operation: "status", ObjectRef: "pr#55", ViewID: "v-auto"})
	stoppedRes, _ := mgr.RefreshOperation(context.Background(), model.CapabilityInvokeRequest{
		Connection:       "poll-mcp",
		Operation:        "status",
		ObjectRef:        "pr#55",
		ViewID:           "v-auto",
		ExpectedRevision: "rev-unverified-99",
	})
	if !stoppedRes.PollStopped || stoppedRes.TargetRevision != "" {
		t.Fatalf("stopped view poll must not echo ExpectedRevision: %+v", stoppedRes)
	}

	// Item #3: RegisterWait initializes NextCheckAt and ProcessDueWaitPolls converges wait!
	w1, wErr := mgr.RegisterWait(model.CapabilityWaitSpec{
		Connection:     "poll-mcp",
		Operation:      "status",
		ObjectRef:      "pr#55",
		TargetRevision: "rev-2",
		Condition:      model.CapabilityWaitCondition{ReviewDecision: "APPROVED"},
		PollIntervalMS: 1000,
	})
	if wErr != nil || w1.NextCheckAt == nil {
		t.Fatalf("expected NextCheckAt initialized on bounded_poll wait, got %+v err=%v", w1, wErr)
	}
	// Before due time -> ProcessDueWaitPolls runs 0 polls.
	if outs := mgr.ProcessDueWaitPolls(context.Background(), nowFn()); len(outs) != 0 {
		t.Fatalf("expected 0 due polls before NextCheckAt, got %+v", outs)
	}
	// Approve rev-2 and advance clock -> ProcessDueWaitPolls satisfies w1!
	liveRev.Store("rev-2")
	liveDec.Store("APPROVED")
	nowMu.Lock()
	now = now.Add(2 * time.Second)
	nowMu.Unlock()
	outs := mgr.ProcessDueWaitPolls(context.Background(), nowFn())
	if len(outs) != 1 || outs[0].Action != "wait_satisfied_notified" || !outs[0].Notified {
		t.Fatalf("expected ProcessDueWaitPolls to satisfy w1, got %+v", outs)
	}

	// Item #4b: Re-registering a brand-new wait for the same (object, condition) is NOT suppressed
	// by completed w1, AND explicit manual RefreshOperation converges it!
	w2, wErr := mgr.RegisterWait(model.CapabilityWaitSpec{
		Connection: "poll-mcp",
		Operation:  "status",
		ObjectRef:  "pr#55",
		Condition:  model.CapabilityWaitCondition{ReviewDecision: "APPROVED"},
	})
	if wErr != nil {
		t.Fatalf("RegisterWait w2: %v", wErr)
	}
	if _, rfErr := mgr.RefreshOperation(context.Background(), model.CapabilityInvokeRequest{
		Connection: "poll-mcp",
		Operation:  "status",
		ObjectRef:  "pr#55",
	}); rfErr != nil {
		t.Fatalf("manual refresh converging w2 failed: %v", rfErr)
	}
	w2After, _ := mgr.GetWait(w2.ID)
	if w2After.Status != "satisfied" || w2After.NotifiedCount != 1 {
		t.Fatalf("expected manual refresh to converge re-registered w2 without old NotificationKey collision, got %+v", w2After)
	}

	// Item #4b: RegisterWait rejects disabled connections and incompatible ops.
	_, _ = mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:       "disabled-conn",
		Kind:       model.CapabilityKindMCP,
		Transport:  "in_memory",
		Ownership:  model.OwnershipExternal,
		Enabled:    false,
		Operations: []model.CapabilityOperationSpec{{Name: "status", ToolName: "status"}},
	})
	if _, err := mgr.RegisterWait(model.CapabilityWaitSpec{
		Connection: "disabled-conn",
		Operation:  "status",
		ObjectRef:  "pr#1",
	}); err == nil || err.Code != "capability_disabled" {
		t.Fatalf("expected capability_disabled on disabled connection wait, got %v", err)
	}

	// Remove upstream tool -> probe marks op incompatible -> RegisterWait rejects operation_incompatible!
	pollSrv.RemoveTools("status")
	_, _ = mgr.ProbeConnection(context.Background(), "poll-mcp")
	if _, err := mgr.RegisterWait(model.CapabilityWaitSpec{
		Connection: "poll-mcp",
		Operation:  "status",
		ObjectRef:  "pr#56",
	}); err == nil || err.Code != "operation_incompatible" {
		t.Fatalf("expected operation_incompatible on removed MCP tool wait, got %v", err)
	}
}
