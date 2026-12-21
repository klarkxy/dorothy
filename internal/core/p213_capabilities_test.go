package core

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestCoreCapabilityHelperProcess acts as a deterministic fake CLI for Core P2-13 integration tests (D158).
func TestCoreCapabilityHelperProcess(t *testing.T) {
	sep := -1
	for i, a := range os.Args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || sep+1 >= len(os.Args) {
		return
	}
	args := os.Args[sep+1:]
	switch args[0] {
	case "core-pr-cli":
		out := map[string]any{
			"object_ref":     "klarkxy/dorothy#15",
			"head_sha":       "sha-core-2",
			"reviewDecision": "APPROVED",
			"checks_passed":  true,
			"args":           args[1:],
			"doro_token":     os.Getenv("DORO_TOKEN"),
			"doro_owner":     os.Getenv("DORO_OWNER_TOKEN"),
			"doro_home":      os.Getenv("DORO_HOME"),
			"doro_restr":     os.Getenv("DORO_RESTRICTED"),
		}
		_ = json.NewEncoder(os.Stdout).Encode(out)
		os.Exit(0)
	}
}

func coreHelperBin(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return exe
}

// TestP213_V202_CoreWorksWithoutOptionalCapabilitiesAndHintsMissing verifies V2-02:
// removing optional tools, pages, and retrieval while keeping an ACP driver lets main chat,
// history recall, agreements, cognitions, dreaming, and reminders keep working, while missing
// optional capabilities report clear isolated errors at their entrypoints.
func TestP213_V202_CoreWorksWithoutOptionalCapabilitiesAndHintsMissing(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = true

	acpFactory := newFakeACPFactory()
	acpFactory.onPrompt = func(_ *fakeACPClient, _ string, text string, onEvent func(model.TurnEvent)) (string, error) {
		reply := "好的，主对话正常运行。"
		if strings.Contains(text, "做梦") || strings.Contains(text, "JSON") {
			reply = `{"summary":"dream pass ok","ops":[]}`
		}
		if onEvent != nil {
			onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: reply})
		}
		return "end_turn", nil
	}
	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   acpFactory.New,
		Browser:        nil,
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	// Explicitly clear optional browser controller to simulate removing optional browser/pages.
	eng.browser = nil
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Close()

	info := eng.IPCInfo()

	// 1. Main conversation turn works with ACP driver.
	evCh, unsub := eng.Subscribe()
	defer unsub()
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "你好，测试核心闭环 V2-02"}); err != nil {
		t.Fatalf("Send master message: %v", err)
	}
	waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventTurnDone
	})

	// 2. History recall works.
	resp, body := ipcDoWithToken(t, info.Addr, info.Token, http.MethodGet, "/v1/history/recent?limit=10", nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "V2-02") {
		t.Fatalf("history recent failed: status=%d body=%s", resp.StatusCode, string(body))
	}
	var msgs []model.HistoryMessage
	_ = json.Unmarshal(body, &msgs)
	masterMsgID := ""
	for _, m := range msgs {
		if m.Speaker == model.SpeakerMaster {
			masterMsgID = m.ID
			break
		}
	}
	if masterMsgID == "" {
		t.Fatalf("expected persisted master message in history: %+v", msgs)
	}

	// 3. Agreements, cognitions, reminders, and dream all work.
	resp, body = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/agreements", model.AgreementAddRequest{
		Text:        "优先使用只读工具",
		SourceMsgID: masterMsgID,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("agreement add failed: status=%d body=%s", resp.StatusCode, string(body))
	}
	resp, body = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/cognitions", model.CognitionAddRequest{
		Text: "主人偏好简洁日志",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("cognition add failed: status=%d body=%s", resp.StatusCode, string(body))
	}
	due := time.Now().UTC().Add(2 * time.Hour)
	resp, body = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/reminders", model.ReminderAddRequest{
		Text:   "检查日报",
		FireAt: &due,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("reminder add failed: status=%d body=%s", resp.StatusCode, string(body))
	}
	resp, body = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/dream/trigger", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dream trigger failed: status=%d body=%s", resp.StatusCode, string(body))
	}

	// 4. Optional capability catalog is empty with clear hint; invoking missing capability or nil browser
	//    surfaces isolated errors without harming Core.
	resp, body = ipcDoWithToken(t, info.Addr, info.Token, http.MethodGet, "/v1/apps", nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "No managed external capabilities registered") {
		t.Fatalf("expected empty app list with hint: status=%d body=%s", resp.StatusCode, string(body))
	}
	resp, body = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/missing-tool/ops/query/invoke", map[string]any{}, nil)
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(body), "capability_unavailable") {
		t.Fatalf("expected isolated capability_unavailable error: status=%d body=%s", resp.StatusCode, string(body))
	}
	resp, body = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/browser/action", model.BrowserActionRequest{Action: "snapshot"}, nil)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), "browser_unavailable") {
		t.Fatalf("expected isolated browser_unavailable error: status=%d body=%s", resp.StatusCode, string(body))
	}
}

// TestP213_CoreIPCZeroInferenceAndRestartDurability verifies V2-03, V2-05, V2-11, V2-19 across
// HTTP IPC, zero-inference deterministic notifications, and full Core restart recovery.
func TestP213_CoreIPCZeroInferenceAndRestartDurability(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	acpFactory := newFakeACPFactory()
	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   acpFactory.New,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Attach deterministic in-memory MCP PR server.
	var prApproved atomic.Bool
	prSrv := mcp.NewServer(&mcp.Implementation{Name: "core-pr-mcp", Version: "1.0.0"}, nil)
	prSrv.AddTool(&mcp.Tool{
		Name:        "get_pr",
		Description: "Read PR status",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		dec := "PENDING"
		chk := false
		if prApproved.Load() {
			dec = "APPROVED"
			chk = true
		}
		raw, _ := json.Marshal(map[string]any{
			"object_ref":     "klarkxy/dorothy#15",
			"head_sha":       "sha-core-2",
			"reviewDecision": dec,
			"checks_passed":  chk,
		})
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
		}, nil
	})
	attachPRTransport := func(e *Engine) {
		e.Capabilities().RegisterInMemoryTransport("pr-mcp", func(ctx context.Context) (mcp.Transport, error) {
			cTr, sTr := mcp.NewInMemoryTransports()
			if _, err := prSrv.Connect(ctx, sTr, nil); err != nil {
				return nil, err
			}
			return cTr, nil
		})
	}
	attachPRTransport(eng)

	info := eng.IPCInfo()
	evCh, unsub := eng.Subscribe()
	defer unsub()

	var capNotifs []model.Event
	var capNotifMu sync.Mutex
	stopCollect := make(chan struct{})
	collectDone := make(chan struct{})
	go func() {
		defer close(collectDone)
		for {
			select {
			case ev, ok := <-evCh:
				if !ok {
					return
				}
				if ev.Kind == model.EventCapabilityNotification {
					capNotifMu.Lock()
					capNotifs = append(capNotifs, ev)
					capNotifMu.Unlock()
				}
			case <-stopCollect:
				return
			}
		}
	}()

	// 1. Register MCP capability via HTTP IPC.
	resp, body := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/register", model.CapabilityConnectionConfig{
		Name:      "pr-mcp",
		Kind:      model.CapabilityKindMCP,
		Transport: "in_memory",
		Ownership: model.OwnershipExternal,
		Account:   "gh-work",
		Enabled:   true,
		Operations: []model.CapabilityOperationSpec{
			{Name: "pr-view", ToolName: "get_pr", Exposure: model.ExposureAlways, ExpectedFields: []string{"head_sha", "reviewDecision"}},
			{Name: "pr-extra", ToolName: "get_pr", Exposure: model.ExposureOnDemand},
		},
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("register pr-mcp failed: status=%d body=%s", resp.StatusCode, string(body))
	}

	// 2. Register deterministic wait for sha-core-2 via HTTP IPC.
	resp, body = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/watches", model.CapabilityWaitSpec{
		ID:             "wait-pr-15",
		Connection:     "pr-mcp",
		Operation:      "pr-view",
		ObjectRef:      "klarkxy/dorothy#15",
		TargetRevision: "sha-core-2",
		Condition:      model.CapabilityWaitCondition{ReviewDecision: "APPROVED", RequiredChecksPassed: true},
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("register watch failed: status=%d body=%s", resp.StatusCode, string(body))
	}

	// 3. Stale revision event -> ignored, zero notifications, zero ACP inference!
	resp, body = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/events", model.CapabilityExternalEvent{
		EventID:    "ev-old-1",
		Kind:       "review_event",
		Connection: "pr-mcp",
		ObjectRef:  "klarkxy/dorothy#15",
		Revision:   "sha-old-1",
	}, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "ignored_stale_revision") {
		t.Fatalf("expected ignored_stale_revision: status=%d body=%s", resp.StatusCode, string(body))
	}

	// 4. Approve sha-core-2 and deliver completion twice -> EXACTLY 1 notification, 0 ACP prompts!
	prApproved.Store(true)
	resp, body = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/events", model.CapabilityExternalEvent{
		EventID:    "ev-pass-1",
		Kind:       "review_event",
		Connection: "pr-mcp",
		ObjectRef:  "klarkxy/dorothy#15",
		Revision:   "sha-core-2",
	}, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "wait_satisfied_notified") {
		t.Fatalf("expected wait_satisfied_notified: status=%d body=%s", resp.StatusCode, string(body))
	}
	resp, body = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/events", model.CapabilityExternalEvent{
		EventID:    "ev-pass-2",
		Kind:       "review_event",
		Connection: "pr-mcp",
		ObjectRef:  "klarkxy/dorothy#15",
		Revision:   "sha-core-2",
	}, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "ignored_duplicate") {
		t.Fatalf("expected ignored_duplicate on second arrival: status=%d body=%s", resp.StatusCode, string(body))
	}

	// 5. Revoke pr-extra before restart to verify revocation durability.
	resp, body = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/pr-mcp/ops/pr-extra/revoke", model.CapabilityRevokeRequest{
		Reason: "deprecated",
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke pr-extra failed: status=%d body=%s", resp.StatusCode, string(body))
	}

	// Verify ZERO ACP prompts were launched!
	if prompts := len(acpFactory.allPrompts()); prompts != 0 {
		t.Fatalf("expected 0 ACP inference prompts for deterministic capability operations, got %d", prompts)
	}

	close(stopCollect)
	<-collectDone
	capNotifMu.Lock()
	gotNotifs := len(capNotifs)
	if gotNotifs != 1 || capNotifs[0].Capability == nil || capNotifs[0].Capability.WokeModel {
		capNotifMu.Unlock()
		t.Fatalf("expected exactly 1 zero-wake EventCapabilityNotification, got %+v", capNotifs)
	}
	capNotifMu.Unlock()

	if err := eng.Close(); err != nil {
		t.Fatalf("Close engine 1: %v", err)
	}

	// 6. Restart Engine on the SAME data dir -> connections, revocation, and satisfied wait persist!
	eng2, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   acpFactory.New,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine 2: %v", err)
	}
	if err := eng2.Start(context.Background()); err != nil {
		t.Fatalf("Start 2: %v", err)
	}
	defer eng2.Close()
	attachPRTransport(eng2)

	info2 := eng2.IPCInfo()

	// Revoked op remains revoked after restart.
	resp, body = ipcDoWithToken(t, info2.Addr, info2.Token, http.MethodPost, "/v1/apps/pr-mcp/ops/pr-extra/invoke", map[string]any{}, nil)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "action_revoked") {
		t.Fatalf("expected action_revoked after restart: status=%d body=%s", resp.StatusCode, string(body))
	}

	// Re-delivering completion event after restart MUST NOT emit a second notification!
	resp, body = ipcDoWithToken(t, info2.Addr, info2.Token, http.MethodPost, "/v1/apps/events", model.CapabilityExternalEvent{
		EventID:    "ev-after-restart",
		Kind:       "review_event",
		Connection: "pr-mcp",
		ObjectRef:  "klarkxy/dorothy#15",
		Revision:   "sha-core-2",
	}, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "ignored_duplicate") {
		t.Fatalf("expected ignored_duplicate after restart: status=%d body=%s", resp.StatusCode, string(body))
	}
	if prompts := len(acpFactory.allPrompts()); prompts != 0 {
		t.Fatalf("expected still 0 ACP prompts after restart, got %d", prompts)
	}
}

// TestP213_V271_RevokeActionLeavesHarnessUntouchedAndBlocksExternalImpersonation verifies V2-71:
// revoking a `doro app` action closes only that Dorothy entrypoint without modifying ACP harness
// config, allows harness native tools/subagents to keep running, strips Dorothy credentials from
// external tool processes, and rejects unauthorized / spoofed callers.
func TestP213_V271_RevokeActionLeavesHarnessUntouchedAndBlocksExternalImpersonation(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	// Seed an existing local harness settings file inside workspace to prove Dorothy never mutates it.
	claudeDir := filepath.Join(cfg.WorkspaceDir, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatalf("mkdir .claude: %v", err)
	}
	harnessSettingsPath := filepath.Join(claudeDir, "settings.local.json")
	originalSettings := []byte("{\"permissions\":{\"allow\":[\"Bash(gh:*)\"]}}\n")
	if err := os.WriteFile(harnessSettingsPath, originalSettings, 0o600); err != nil {
		t.Fatalf("write harness settings: %v", err)
	}

	acpFactory := newFakeACPFactory()
	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   acpFactory.New,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Close()

	info := eng.IPCInfo()
	harnessBefore := eng.getConfig().Harness
	exe := coreHelperBin(t)

	// 1. Register managed CLI action `gh-local/pr-view` and `gh-local/pr-list`.
	resp, body := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/register", model.CapabilityConnectionConfig{
		Name:      "gh-local",
		Kind:      model.CapabilityKindCLI,
		Ownership: model.OwnershipManaged,
		Workspace: "proj-dorothy",
		Command:   exe,
		BaseArgs:  []string{"-test.run=^TestCoreCapabilityHelperProcess$", "--", "core-pr-cli"},
		Enabled:   true,
		Operations: []model.CapabilityOperationSpec{
			{Name: "pr-view", Exposure: model.ExposureAlways, ExpectedFields: []string{"head_sha"}},
			{Name: "pr-list", Exposure: model.ExposureOnDemand, ExpectedFields: []string{"head_sha"}},
		},
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("register gh-local: status=%d body=%s", resp.StatusCode, string(body))
	}

	// 2. Invoke `gh-local/pr-view` and verify external process received zero Dorothy tokens & DORO_RESTRICTED=1.
	t.Setenv("DORO_TOKEN", info.Token)
	t.Setenv("DORO_HOME", dir)
	resp, body = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/gh-local/ops/pr-view/invoke", model.CapabilityInvokeRequest{
		Args: []string{"--pr", "15"},
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("invoke gh-local/pr-view: status=%d body=%s", resp.StatusCode, string(body))
	}
	var invRes model.CapabilityInvokeResult
	_ = json.Unmarshal(body, &invRes)
	if invRes.Structured["doro_token"] != "" || invRes.Structured["doro_owner"] != "" || invRes.Structured["doro_home"] != "" {
		t.Fatalf("external CLI must not inherit Dorothy auth/home env: %#v", invRes.Structured)
	}
	if invRes.Structured["doro_restr"] != "1" {
		t.Fatalf("external CLI must run with DORO_RESTRICTED=1: %#v", invRes.Structured)
	}

	// 3. Scoped AppView authorization check: view granted ONLY `gh-local/pr-view` cannot invoke `gh-local/pr-list`
	//    nor bypass path target via mismatched request body!
	viewGrant, gErr := eng.Auth().IssueViewGrant("view-pr", "proj-dorothy", []model.ActionName{model.ActionAppList, model.ActionAppInvoke}, []string{"gh-local/pr-view"})
	if gErr != nil {
		t.Fatalf("IssueViewGrant: %v", gErr)
	}
	resp, body = ipcDoWithToken(t, info.Addr, viewGrant.Token, http.MethodGet, "/v1/apps?search=GH-local+pr", nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "pr-view") || strings.Contains(string(body), "pr-list") || strings.Contains(string(body), "connections") {
		t.Fatalf("scoped operation search: %d %s", resp.StatusCode, body)
	}
	resp, _ = ipcDoWithToken(t, info.Addr, viewGrant.Token, http.MethodPost, "/v1/apps/gh-local/ops/pr-view/invoke", map[string]any{}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected authorized AppView to invoke gh-local/pr-view, got %d", resp.StatusCode)
	}
	resp, _ = ipcDoWithToken(t, info.Addr, viewGrant.Token, http.MethodPost, "/v1/apps/gh-local/ops/pr-list/invoke", map[string]any{}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected AppView denied on ungranted gh-local/pr-list, got %d", resp.StatusCode)
	}
	// Body target spoofing attempt while hitting authorized path MUST fail!
	resp, body = ipcDoWithToken(t, info.Addr, viewGrant.Token, http.MethodPost, "/v1/apps/gh-local/ops/pr-view/invoke", map[string]any{
		"connection": "gh-local",
		"operation":  "pr-list",
	}, nil)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "target_mismatch") {
		t.Fatalf("expected target_mismatch on body/path spoofing, got status=%d body=%s", resp.StatusCode, string(body))
	}

	// Restricted task segment cannot register or invoke ungranted capabilities.
	taskGrant, tErr := eng.Auth().IssueSegmentAttempt("seg-task-1", "att-1", model.DefaultSegmentScope(model.SegmentRoleTask, "proj-dorothy", "t1"))
	if tErr != nil {
		t.Fatalf("IssueSegmentAttempt task: %v", tErr)
	}
	resp, _ = ipcDoWithToken(t, info.Addr, taskGrant.Token, http.MethodPost, "/v1/apps/gh-local/ops/pr-view/invoke", map[string]any{}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("task segment should not invoke ungranted doro app op, got %d", resp.StatusCode)
	}

	// 4. Revoke ONLY `gh-local/pr-view`.
	resp, body = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/gh-local/ops/pr-view/revoke", model.CapabilityRevokeRequest{
		Reason: "close dorothy entrypoint only",
	}, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"harness_config_untouched":true`) {
		t.Fatalf("revoke failed: status=%d body=%s", resp.StatusCode, string(body))
	}

	// Revoked Dorothy entrypoint is immediately closed (even for owner/CLI and previously-granted AppView).
	resp, body = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/gh-local/ops/pr-view/invoke", map[string]any{}, nil)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "action_revoked") {
		t.Fatalf("expected 403 action_revoked after revoke: status=%d body=%s", resp.StatusCode, string(body))
	}
	resp, _ = ipcDoWithToken(t, info.Addr, viewGrant.Token, http.MethodPost, "/v1/apps/gh-local/ops/pr-view/invoke", map[string]any{}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected AppView blocked after single-op revoke, got %d", resp.StatusCode)
	}

	// 5. Harness config and local workspace harness settings are untouched!
	harnessAfter := eng.getConfig().Harness
	if harnessAfter.Kind != harnessBefore.Kind || harnessAfter.Model != harnessBefore.Model || harnessAfter.Effort != harnessBefore.Effort {
		t.Fatalf("harness config changed after capability revoke: before=%+v after=%+v", harnessBefore, harnessAfter)
	}
	gotSettings, rErr := os.ReadFile(harnessSettingsPath)
	if rErr != nil || !bytes.Equal(gotSettings, originalSettings) {
		t.Fatalf("workspace harness settings mutated! got=%q want=%q err=%v", string(gotSettings), string(originalSettings), rErr)
	}

	// 6. ACP harness still works natively (can invoke its own tools / native subagents without Dorothy interference).
	evCh, unsub := eng.Subscribe()
	defer unsub()
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "请直接用底座自带工具查询"}); err != nil {
		t.Fatalf("Send after revoke: %v", err)
	}
	waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventTurnDone
	})

	// 7. Unmanaged external process / native subagent has no implicit Dorothy authorization and cannot spoof a Dorothy segment!
	resp, _ = ipcDoWithToken(t, info.Addr, "", http.MethodGet, "/v1/apps", nil, map[string]string{
		"X-Doro-Caller":  "owner_cli",
		"X-Doro-Segment": "seg-main",
	})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated external process must be rejected with 401, got %d", resp.StatusCode)
	}
	resp, body = ipcDoWithToken(t, info.Addr, taskGrant.Token, http.MethodGet, "/v1/apps", nil, map[string]string{
		"X-Doro-Caller":  "owner_cli",
		"X-Doro-Segment": "seg-main",
	})
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "identity_spoof_rejected") {
		t.Fatalf("spoofed segment/caller headers must be rejected with 403 identity_spoof_rejected: status=%d body=%s", resp.StatusCode, string(body))
	}
}

// TestP213_StandaloneOwnerAuthForCapabilityMutations verifies that in standalone headless mode
// (no desktop App, no model), registering/revoking/removing capabilities requires DORO_OWNER_TOKEN
// while local CLI can list and invoke already-exposed read-only queries (V2-03, V2-70, V2-71).
func TestP213_StandaloneOwnerAuthForCapabilityMutations(t *testing.T) {
	dir := t.TempDir()
	ownerToken := strings.Repeat("a", 2*ipcTokenBytes)
	eng, _, err := StartLocal(context.Background(), LocalOptions{
		DataDir:    dir,
		Standalone: true,
		OwnerToken: ownerToken,
	})
	if err != nil {
		t.Fatalf("StartLocal: %v", err)
	}
	defer eng.Close()

	info := eng.IPCInfo()
	exe := coreHelperBin(t)

	regCfg := model.CapabilityConnectionConfig{
		Name:      "headless-gh",
		Kind:      model.CapabilityKindCLI,
		Ownership: model.OwnershipManaged,
		Command:   exe,
		BaseArgs:  []string{"-test.run=^TestCoreCapabilityHelperProcess$", "--", "core-pr-cli"},
		Enabled:   true,
		Operations: []model.CapabilityOperationSpec{
			{Name: "pr-view", Exposure: model.ExposureAlways, ExpectedFields: []string{"head_sha"}},
		},
	}

	// Local CLI (ipc.json token) cannot register capabilities in standalone mode.
	resp, body := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/register", regCfg, nil)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "owner_capability_required") {
		t.Fatalf("expected 403 owner_capability_required for local CLI register in standalone mode: status=%d body=%s", resp.StatusCode, string(body))
	}

	// Owner token succeeds in registering.
	resp, body = ipcDoWithToken(t, info.Addr, ownerToken, http.MethodPost, "/v1/apps/register", regCfg, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("owner register in standalone mode failed: status=%d body=%s", resp.StatusCode, string(body))
	}

	// Local CLI CAN query without desktop App or ACP model (V2-03).
	resp, body = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/headless-gh/ops/pr-view/invoke", map[string]any{}, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"sha-core-2"`) {
		t.Fatalf("headless local CLI invoke failed: status=%d body=%s", resp.StatusCode, string(body))
	}

	// Local CLI cannot revoke or remove in standalone mode.
	resp, _ = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/headless-gh/ops/pr-view/revoke", map[string]any{}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for local CLI revoke in standalone mode, got %d", resp.StatusCode)
	}
	resp, _ = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/headless-gh/remove", nil, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for local CLI remove in standalone mode, got %d", resp.StatusCode)
	}

	// Owner token revokes cleanly.
	resp, _ = ipcDoWithToken(t, info.Addr, ownerToken, http.MethodPost, "/v1/apps/headless-gh/ops/pr-view/revoke", model.CapabilityRevokeRequest{Reason: "owner revoke"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("owner revoke in standalone mode failed: status=%d", resp.StatusCode)
	}
}

// TestP213_VerifierRegressions_FilePathAndWatchWorkspaceScope verifies verifier #46 finding #1:
// 1) HTTP IPC rejects server-side file_path reads, and
// 2) ActionAppWatchList enforces workspace/project scope isolation for segments and views.
func TestP213_VerifierRegressions_FilePathAndWatchWorkspaceScope(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newFakeACPFactory().New,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Close()

	info := eng.IPCInfo()
	exe := coreHelperBin(t)

	for _, pair := range []struct {
		name string
		ws   string
		ref  string
	}{
		{name: "conn-a", ws: "proj-a", ref: "proj-a#1"},
		{name: "conn-b", ws: "proj-b", ref: "proj-b#2"},
	} {
		resp, body := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/register", model.CapabilityConnectionConfig{
			Name:      pair.name,
			Kind:      model.CapabilityKindCLI,
			Workspace: pair.ws,
			Command:   exe,
			BaseArgs:  []string{"-test.run=^TestCoreCapabilityHelperProcess$", "--", "core-pr-cli"},
			Enabled:   true,
			Operations: []model.CapabilityOperationSpec{
				{Name: "pr-view", Exposure: model.ExposureAlways},
			},
		}, nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("register %s: status=%d body=%s", pair.name, resp.StatusCode, string(body))
		}
		resp, body = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/watches", model.CapabilityWaitSpec{
			Connection:     pair.name,
			Operation:      "pr-view",
			ObjectRef:      pair.ref,
			TargetRevision: "sha-core-2",
		}, nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("watch %s: status=%d body=%s", pair.name, resp.StatusCode, string(body))
		}
	}

	// 1. Server-side file_path in invoke or refresh MUST be rejected with 400 file_path_not_allowed.
	ipcJSONPath := filepath.Join(dir, "ipc.json")
	resp, body := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/conn-a/ops/pr-view/invoke", model.CapabilityInvokeRequest{
		FilePath: ipcJSONPath,
	}, nil)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "file_path_not_allowed") {
		t.Fatalf("expected 400 file_path_not_allowed on invoke with file_path: status=%d body=%s", resp.StatusCode, string(body))
	}
	resp, body = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/conn-a/ops/pr-view/refresh", model.CapabilityInvokeRequest{
		FilePath: ipcJSONPath,
	}, nil)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "file_path_not_allowed") {
		t.Fatalf("expected 400 file_path_not_allowed on refresh with file_path: status=%d body=%s", resp.StatusCode, string(body))
	}

	// 2. Branch segment scoped to proj-a sees ONLY conn-a's wait, and ?connection=conn-b is 403 forbidden.
	branchA, gErr := eng.Auth().IssueSegmentAttempt("seg-branch-a", "att-1", model.DefaultSegmentScope(model.SegmentRoleBranch, "proj-a", ""))
	if gErr != nil {
		t.Fatalf("IssueSegmentAttempt branch-a: %v", gErr)
	}
	resp, body = ipcDoWithToken(t, info.Addr, branchA.Token, http.MethodGet, "/v1/apps/watches", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("branch-a watch list failed: status=%d body=%s", resp.StatusCode, string(body))
	}
	var branchWaits []model.CapabilityWaitRecord
	_ = json.Unmarshal(body, &branchWaits)
	if len(branchWaits) != 1 || branchWaits[0].Connection != "conn-a" {
		t.Fatalf("branch-a leaked cross-workspace waits: %+v", branchWaits)
	}
	resp, _ = ipcDoWithToken(t, info.Addr, branchA.Token, http.MethodGet, "/v1/apps/watches?connection=conn-b", nil, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for branch-a querying conn-b watches, got %d", resp.StatusCode)
	}

	// 3. AppView scoped to proj-a sees ONLY proj-a waits (even with empty AllowedObjects).
	viewA, vErr := eng.Auth().IssueViewGrant("view-a", "proj-a", []model.ActionName{model.ActionAppWatchList}, nil)
	if vErr != nil {
		t.Fatalf("IssueViewGrant view-a: %v", vErr)
	}
	resp, body = ipcDoWithToken(t, info.Addr, viewA.Token, http.MethodGet, "/v1/apps/watches", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("view-a watch list failed: status=%d body=%s", resp.StatusCode, string(body))
	}
	var viewWaits []model.CapabilityWaitRecord
	_ = json.Unmarshal(body, &viewWaits)
	if len(viewWaits) != 1 || viewWaits[0].Connection != "conn-a" {
		t.Fatalf("view-a leaked cross-workspace waits: %+v", viewWaits)
	}
}

// TestP213_GeminiReviewRegressions_AuthScopeAndSchedulerPoll verifies Gemini App PR #55 review items 1, 2, and 3:
// 1) target_id vs params consistency on app.watch/app.watch.list/app.event + unified conn vs conn/op AllowedObjects matching,
// 2) unbound (Workspace == "") global connections denied/filtered for project/workspace-restricted callers unless explicitly allowlisted,
// 3) Engine runSchedulerTick drives due ReadbackBoundedPoll waits to completion with 0 ACP prompts.
func TestP213_GeminiReviewRegressions_AuthScopeAndSchedulerPoll(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	acpFactory := newFakeACPFactory()
	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      acpFactory.New,
		Browser:           &fakeBrowser{},
		DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
		Now:               nowFn,
		SchedulerInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Close()

	info := eng.IPCInfo()
	exe := coreHelperBin(t)

	// Register one workspace-bound connection (proj-a) and one unbound global connection (Workspace == "").
	for _, c := range []model.CapabilityConnectionConfig{
		{
			Name:            "conn-a",
			Kind:            model.CapabilityKindCLI,
			Workspace:       "proj-a",
			Command:         exe,
			BaseArgs:        []string{"-test.run=^TestCoreCapabilityHelperProcess$", "--", "core-pr-cli"},
			Readback:        model.ReadbackBoundedPoll,
			PollIntervalMS:  1000,
			PollMaxAttempts: 3,
			Enabled:         true,
			Operations: []model.CapabilityOperationSpec{
				{Name: "pr-view", Exposure: model.ExposureAlways},
				{Name: "pr-other", Exposure: model.ExposureOnDemand},
			},
		},
		{
			Name:      "global-conn",
			Kind:      model.CapabilityKindCLI,
			Workspace: "",
			Command:   exe,
			BaseArgs:  []string{"-test.run=^TestCoreCapabilityHelperProcess$", "--", "core-pr-cli"},
			Enabled:   true,
			Operations: []model.CapabilityOperationSpec{
				{Name: "pr-view", Exposure: model.ExposureAlways},
			},
		},
	} {
		resp, body := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/register", c, nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("register %s failed: status=%d body=%s", c.Name, resp.StatusCode, string(body))
		}
	}

	// Register waits on conn-a/pr-view, conn-a/pr-other, and global-conn/pr-view.
	for _, spec := range []model.CapabilityWaitSpec{
		{ID: "w-a-view", Connection: "conn-a", Operation: "pr-view", ObjectRef: "klarkxy/dorothy#15", TargetRevision: "sha-core-2", Condition: model.CapabilityWaitCondition{ReviewDecision: "APPROVED"}},
		{ID: "w-a-other", Connection: "conn-a", Operation: "pr-other", ObjectRef: "klarkxy/dorothy#99", TargetRevision: "sha-other"},
		{ID: "w-global", Connection: "global-conn", Operation: "pr-view", ObjectRef: "global#1", TargetRevision: "sha-core-2"},
	} {
		resp, body := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/apps/watches", spec, nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("watch %s failed: status=%d body=%s", spec.ID, resp.StatusCode, string(body))
		}
	}

	// Item #1a: target_id vs params mismatch rejected on app.watch, app.watch.list, and app.event via /v1/actions/invoke.
	opView, _ := eng.Auth().IssueViewGrant("view-op", "proj-a", []model.ActionName{
		model.ActionAppWatch, model.ActionAppWatchList, model.ActionAppEvent, model.ActionAppInvoke,
	}, []string{"conn-a/pr-view"})

	for _, tc := range []struct {
		action   model.ActionName
		targetID string
		params   string
	}{
		{model.ActionAppWatch, "conn-a/pr-view", `{"connection":"conn-a","operation":"pr-other","object_ref":"x"}`},
		{model.ActionAppWatchList, "conn-a", `{"connection":"global-conn"}`},
		{model.ActionAppEvent, "conn-a", `{"event_id":"e1","kind":"review_event","connection":"global-conn"}`},
	} {
		resp, body := ipcDoWithToken(t, info.Addr, opView.Token, http.MethodPost, "/v1/actions/invoke", model.ActionInvokeRequest{
			Action:   tc.action,
			TargetID: tc.targetID,
			Params:   json.RawMessage(tc.params),
		}, nil)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "target_mismatch") {
			t.Fatalf("expected 400 target_mismatch for %s, got status=%d body=%s", tc.action, resp.StatusCode, string(body))
		}
	}

	// Item #1b: Unified AllowedObjects granularity:
	// - op-level grant ("conn-a/pr-view") CAN query GET /v1/apps/watches?connection=conn-a (sees only w-a-view!).
	resp, body := ipcDoWithToken(t, info.Addr, opView.Token, http.MethodGet, "/v1/apps/watches?connection=conn-a", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("op-level view watch list ?connection=conn-a failed: status=%d body=%s", resp.StatusCode, string(body))
	}
	var opWaits []model.CapabilityWaitRecord
	_ = json.Unmarshal(body, &opWaits)
	if len(opWaits) != 1 || opWaits[0].ID != "w-a-view" {
		t.Fatalf("expected only w-a-view for op-level view, got %+v", opWaits)
	}

	// - connection-level grant ("conn-a") CAN invoke POST /v1/apps/conn-a/ops/pr-view/invoke!
	connView, _ := eng.Auth().IssueViewGrant("view-conn", "proj-a", []model.ActionName{model.ActionAppInvoke}, []string{"conn-a"})
	resp, body = ipcDoWithToken(t, info.Addr, connView.Token, http.MethodPost, "/v1/apps/conn-a/ops/pr-view/invoke", map[string]any{}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("connection-level grant should permit op invoke: status=%d body=%s", resp.StatusCode, string(body))
	}

	// Item #2: Unbound global connection denied & filtered for project-restricted segment and workspace-restricted view.
	branchA, _ := eng.Auth().IssueSegmentAttempt("seg-branch-a", "att-1", model.DefaultSegmentScope(model.SegmentRoleBranch, "proj-a", ""))
	resp, body = ipcDoWithToken(t, info.Addr, branchA.Token, http.MethodPost, "/v1/apps/global-conn/ops/pr-view/invoke", map[string]any{}, nil)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "workspace_out_of_scope") {
		t.Fatalf("project-restricted branch must be denied unbound global-conn: status=%d body=%s", resp.StatusCode, string(body))
	}
	resp, body = ipcDoWithToken(t, info.Addr, branchA.Token, http.MethodGet, "/v1/apps", nil, nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(body), `"global-conn"`) {
		t.Fatalf("project-restricted branch app.list must filter out unbound global-conn: status=%d body=%s", resp.StatusCode, string(body))
	}
	resp, body = ipcDoWithToken(t, info.Addr, branchA.Token, http.MethodGet, "/v1/apps/watches", nil, nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(body), `"w-global"`) {
		t.Fatalf("project-restricted branch app.watch.list must filter out unbound global-conn waits: status=%d body=%s", resp.StatusCode, string(body))
	}

	// Workspace-restricted view with empty AllowedObjects is denied global-conn, while explicitly allowlisted view IS allowed.
	wsOnlyView, _ := eng.Auth().IssueViewGrant("view-ws-only", "proj-a", []model.ActionName{model.ActionAppList, model.ActionAppInvoke, model.ActionAppWatchList}, nil)
	resp, _ = ipcDoWithToken(t, info.Addr, wsOnlyView.Token, http.MethodPost, "/v1/apps/global-conn/ops/pr-view/invoke", map[string]any{}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("workspace-restricted view without allowlist must be denied unbound global-conn, got %d", resp.StatusCode)
	}
	allowGlobalView, _ := eng.Auth().IssueViewGrant("view-allow-global", "proj-a", []model.ActionName{model.ActionAppInvoke}, []string{"global-conn/pr-view"})
	resp, _ = ipcDoWithToken(t, info.Addr, allowGlobalView.Token, http.MethodPost, "/v1/apps/global-conn/ops/pr-view/invoke", map[string]any{}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("explicitly allowlisted view should invoke unbound global-conn/pr-view, got %d", resp.StatusCode)
	}

	// Item #3: Engine runSchedulerTick automatically advances due ReadbackBoundedPoll wait w-a-view with 0 ACP prompts!
	nowMu.Lock()
	curNow = curNow.Add(2 * time.Second)
	nowMu.Unlock()
	eng.runSchedulerTick(context.Background())

	wAfter, ok := eng.Capabilities().GetWait("w-a-view")
	if !ok || wAfter.Status != "satisfied" || wAfter.NotifiedCount != 1 {
		t.Fatalf("expected runSchedulerTick to drive bounded_poll wait w-a-view to satisfied, got %+v ok=%v", wAfter, ok)
	}
	if prompts := len(acpFactory.allPrompts()); prompts != 0 {
		t.Fatalf("expected 0 ACP prompts from scheduler wait poll, got %d", prompts)
	}
}
