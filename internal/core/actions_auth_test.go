package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
)

func ipcDoWithToken(
	t *testing.T,
	addr string,
	token string,
	method string,
	path string,
	body any,
	headers map[string]string,
) (*http.Response, []byte) {
	t.Helper()
	var payload *strings.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		payload = strings.NewReader(string(raw))
	} else {
		payload = strings.NewReader("")
	}
	req, err := http.NewRequest(method, addr+path, payload)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out []byte
	buf := make([]byte, 4096)
	for {
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			out = append(out, buf[:n]...)
		}
		if rErr != nil {
			break
		}
	}
	return resp, out
}

// TestV269FourSegmentScopesAndAttenuation verifies D133/D159 scope isolation across
// main, branch, task, and dream segments plus monotonic child-scope attenuation.
func TestV269FourSegmentScopesAndAttenuation(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false
	cfg.Harness.ExtraEnv = map[string]string{
		"ANTHROPIC_API_KEY": "sk-top-secret-value",
	}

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
	defer func() { _ = eng.Close() }()

	// Seed history across two projects and two managed tasks.
	msgProjA, err := eng.history.Append(model.SpeakerMaster, "Dorothy 项目统一使用 bbolt 索引", "seg-0001", "")
	if err != nil {
		t.Fatalf("append msgProjA: %v", err)
	}
	msgProjB, err := eng.history.Append(model.SpeakerMaster, "另一个项目的机密发布计划", "seg-0001", "")
	if err != nil {
		t.Fatalf("append msgProjB: %v", err)
	}
	eng.TagMessageWorkspace(msgProjA.ID, "proj-dorothy")
	eng.TagMessageWorkspace(msgProjB.ID, "proj-other")

	eng.RegisterTask(model.ManagedTask{ID: "task-a1", Workspace: "proj-dorothy", Title: "统一动作授权"})
	eng.RegisterTask(model.ManagedTask{ID: "task-b1", Workspace: "proj-other", Title: "外部项目构建"})

	mainScope := model.DefaultSegmentScope(model.SegmentRoleMain, "proj-dorothy", "")
	branchScope := model.DefaultSegmentScope(model.SegmentRoleBranch, "proj-dorothy", "")
	taskScope := model.DefaultSegmentScope(model.SegmentRoleTask, "proj-dorothy", "task-a1")
	dreamScope := model.DefaultSegmentScope(model.SegmentRoleDream, "", "")

	// Child attenuation invariant: attempting to widen a task child scope derived from branchScope
	// must clamp workspace, memory, config write, and prohibited actions.
	widenedReq := model.SegmentScope{
		Role:             model.SegmentRoleTask,
		Workspace:        "proj-other",
		AllowedProjects:  []string{"proj-dorothy", "proj-other"},
		Memory:           model.MemoryAccessFull,
		AllowFork:        true,
		AllowConfigWrite: true,
		AllowedActions:   []model.ActionName{model.ActionConfigSet, model.ActionAgreementAdd, model.ActionTaskReport},
	}
	attenuated := model.AttenuateSegmentScope(branchScope, widenedReq, "seg-branch-1")
	if attenuated.AllowConfigWrite || attenuated.Memory != model.MemoryAccessProject {
		t.Fatalf("child scope widened memory or config write: %+v", attenuated)
	}
	if !slices.Equal(attenuated.AllowedProjects, []string{"proj-dorothy"}) || attenuated.Workspace != "" {
		t.Fatalf("child scope leaked unauthorized project: %+v", attenuated)
	}
	if slices.Contains(attenuated.AllowedActions, model.ActionConfigSet) || slices.Contains(attenuated.AllowedActions, model.ActionAgreementAdd) {
		t.Fatalf("child scope retained actions absent from parent branchScope: %+v", attenuated.AllowedActions)
	}

	mainGrant, _ := eng.Auth().IssueSegmentAttempt("seg-main", "att-1", mainScope)
	branchGrant, _ := eng.Auth().IssueSegmentAttempt("seg-branch", "att-1", branchScope)
	taskGrant, _ := eng.Auth().IssueSegmentAttempt("seg-task", "att-1", taskScope)
	dreamGrant, _ := eng.Auth().IssueSegmentAttempt("seg-dream", "att-1", dreamScope)

	addr := eng.IPCInfo().Addr

	// 1. Discovery filtering & secret redaction.
	for _, tc := range []struct {
		name     string
		token    string
		mustHave []model.ActionName
		mustOmit []model.ActionName
	}{
		{
			name:     "main",
			token:    mainGrant.Token,
			mustHave: []model.ActionName{model.ActionAgreementAdd, model.ActionCognitionAdd, model.ActionTaskComplete, model.ActionConfigGet},
			mustOmit: []model.ActionName{model.ActionConfigSet, model.ActionDreamCandidate},
		},
		{
			name:     "branch",
			token:    branchGrant.Token,
			mustHave: []model.ActionName{model.ActionCognitionAdd, model.ActionTaskComplete, model.ActionHistorySearch},
			mustOmit: []model.ActionName{model.ActionAgreementAdd, model.ActionConfigSet, model.ActionDreamTrigger},
		},
		{
			name:     "task",
			token:    taskGrant.Token,
			mustHave: []model.ActionName{model.ActionHistorySearch, model.ActionTaskGet, model.ActionTaskReport},
			mustOmit: []model.ActionName{model.ActionTaskComplete, model.ActionAgreementAdd, model.ActionCognitionAdd, model.ActionConfigSet},
		},
		{
			name:     "dream",
			token:    dreamGrant.Token,
			mustHave: []model.ActionName{model.ActionHistoryRecent, model.ActionCognitionList, model.ActionDreamCandidate},
			mustOmit: []model.ActionName{model.ActionAgreementAdd, model.ActionCognitionAdd, model.ActionTaskGet, model.ActionConfigSet},
		},
	} {
		resp, raw := ipcDoWithToken(t, addr, tc.token, http.MethodGet, "/v1/actions", nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s GET /v1/actions status=%d body=%s", tc.name, resp.StatusCode, string(raw))
		}
		var cat model.ActionCatalogResponse
		if err := json.Unmarshal(raw, &cat); err != nil {
			t.Fatalf("%s decode catalog: %v", tc.name, err)
		}
		gotNames := make([]model.ActionName, 0, len(cat.Actions))
		for _, s := range cat.Actions {
			gotNames = append(gotNames, s.Name)
		}
		for _, want := range tc.mustHave {
			if !slices.Contains(gotNames, want) {
				t.Errorf("%s catalog missing expected action %q (got %v)", tc.name, want, gotNames)
			}
		}
		for _, banned := range tc.mustOmit {
			if slices.Contains(gotNames, banned) {
				t.Errorf("%s catalog leaked forbidden action %q", tc.name, banned)
			}
		}
	}

	// Verify config.get redacts secret values while listing key names.
	resp, raw := ipcDoWithToken(t, addr, mainGrant.Token, http.MethodGet, "/v1/config", nil, nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), "sk-top-secret-value") {
		t.Fatalf("config.get leaked secret or failed: status=%d body=%s", resp.StatusCode, string(raw))
	}
	if !strings.Contains(string(raw), "ANTHROPIC_API_KEY") {
		t.Fatalf("expected extra_env_keys to report ANTHROPIC_API_KEY without value: %s", string(raw))
	}

	// 2. Cross-project history & task isolation across the four roles.
	// main reads both projects; branch and task see proj-dorothy but are blocked from proj-other.
	resp, _ = ipcDoWithToken(t, addr, mainGrant.Token, http.MethodGet, "/v1/history/msg/"+url.PathEscape(msgProjB.ID), nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("main expected 200 reading proj-other message, got %d", resp.StatusCode)
	}
	for _, tok := range []string{branchGrant.Token, taskGrant.Token} {
		resp, _ = ipcDoWithToken(t, addr, tok, http.MethodGet, "/v1/history/msg/"+url.PathEscape(msgProjB.ID), nil, nil)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("scoped segment expected 403 reading proj-other message, got %d", resp.StatusCode)
		}
		resp, raw = ipcDoWithToken(t, addr, tok, http.MethodGet, "/v1/history/search?q=机密", nil, nil)
		if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), "机密") {
			t.Fatalf("scoped segment search leaked proj-other hit: status=%d body=%s", resp.StatusCode, string(raw))
		}
	}

	// 3. Task reporting vs task acceptance/completion and cross-task isolation.
	resp, raw = ipcDoWithToken(t, addr, taskGrant.Token, http.MethodPost, "/v1/tasks/task-a1/report", model.TaskReportRequest{
		ProgressNote: "已完成动作表与鉴权单测",
		Evidence:     "go test ./internal/core",
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("task segment failed to report bound task-a1: %d %s", resp.StatusCode, string(raw))
	}
	// Task segment cannot self-complete task-a1, cannot read task-b1, cannot write agreements/cognitions/config.
	for _, denied := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/v1/tasks/task-a1/complete", nil},
		{http.MethodGet, "/v1/tasks/task-b1", nil},
		{http.MethodPost, "/v1/agreements", model.AgreementAddRequest{Text: "越权约定", SourceMsgID: msgProjA.ID}},
		{http.MethodPost, "/v1/cognitions", model.CognitionAddRequest{Text: "越权认知"}},
		{http.MethodPost, "/v1/config", map[string]any{"theme": "dark"}},
	} {
		r, b := ipcDoWithToken(t, addr, taskGrant.Token, denied.method, denied.path, denied.body, nil)
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("task segment expected 403 on %s %s, got %d (%s)", denied.method, denied.path, r.StatusCode, string(b))
		}
	}

	// Dream segment can submit an inactive candidate, but cannot directly write cognitions/agreements/tasks.
	resp, raw = ipcDoWithToken(t, addr, dreamGrant.Token, http.MethodPost, "/v1/dream/candidates", model.DreamCandidateRequest{
		Kind: "cognition", Text: "主人偏好早晨回顾提醒", Reason: "历史归纳",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("dream candidate submission failed: %d %s", resp.StatusCode, string(raw))
	}
	for _, denied := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/v1/cognitions", model.CognitionAddRequest{Text: "做梦直接写认知"}},
		{http.MethodPost, "/v1/agreements", model.AgreementAddRequest{Text: "做梦改约定", SourceMsgID: msgProjA.ID}},
		{http.MethodGet, "/v1/tasks/task-a1", nil},
	} {
		r, _ := ipcDoWithToken(t, addr, dreamGrant.Token, denied.method, denied.path, denied.body, nil)
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("dream segment expected 403 on %s %s, got %d", denied.method, denied.path, r.StatusCode)
		}
	}
}

// TestV270AntiSpoofRotationSealAndBoundaryReport verifies that ACP subprocesses receive
// dedicated segment-attempt capabilities (never ipc.json's token), spoofing owner or parent
// segment IDs fails with 403, segment rotation seals and revokes old attempts immediately,
// and same-account local file readability is honestly disclosed.
func TestV270AntiSpoofRotationSealAndBoundaryReport(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	factory := newFakeACPFactory()
	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: 25 * time.Millisecond,
		DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	evCh, unsub := eng.Subscribe()
	defer unsub()

	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "启动首段"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot
	})

	prompts := factory.allPrompts()
	if len(prompts) != 1 {
		t.Fatalf("expected 1 prompt, got %d", len(prompts))
	}
	seg1Token := prompts[0].DorothyToken
	ipcInfo := eng.IPCInfo()
	if seg1Token == "" || seg1Token == ipcInfo.Token || !strings.HasPrefix(seg1Token, "seg_") {
		t.Fatalf("ACP subprocess must receive a scoped seg_ capability distinct from ipc.json token: got %q vs ipc %q", seg1Token, ipcInfo.Token)
	}
	if prompts[0].DorothyHome != "" {
		t.Fatalf("ACP subprocess must not receive DOROTHY_HOME discovery path, got %q", prompts[0].DorothyHome)
	}

	// 1. Spoofing owner or parent segment ID via headers or invoke payload must be rejected with 403.
	taskGrant, _ := eng.Auth().IssueSegmentAttempt("seg-child", "att-1", model.DefaultSegmentScope(model.SegmentRoleTask, "proj-a", "t1"))
	resp, raw := ipcDoWithToken(t, ipcInfo.Addr, taskGrant.Token, http.MethodGet, "/v1/status", nil, map[string]string{
		"X-Dorothy-Caller": "owner_client",
	})
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(raw), "identity_spoof_rejected") {
		t.Fatalf("expected 403 identity_spoof_rejected on caller spoof, got %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = ipcDoWithToken(t, ipcInfo.Addr, taskGrant.Token, http.MethodGet, "/v1/status", nil, map[string]string{
		"X-Dorothy-Segment": "seg-0001",
	})
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(raw), "identity_spoof_rejected") {
		t.Fatalf("expected 403 identity_spoof_rejected on parent segment spoof, got %d %s", resp.StatusCode, string(raw))
	}

	// 2. Issuing a new attempt on seg-child revokes att-1 immediately.
	taskGrant2, _ := eng.Auth().IssueSegmentAttempt("seg-child", "att-2", model.DefaultSegmentScope(model.SegmentRoleTask, "proj-a", "t1"))
	resp, raw = ipcDoWithToken(t, ipcInfo.Addr, taskGrant.Token, http.MethodGet, "/v1/status", nil, nil)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(raw), "attempt_revoked") {
		t.Fatalf("expected superseded attempt att-1 to fail with 403 attempt_revoked, got %d %s", resp.StatusCode, string(raw))
	}
	resp, _ = ipcDoWithToken(t, ipcInfo.Addr, taskGrant2.Token, http.MethodGet, "/v1/status", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected active attempt att-2 to succeed, got %d", resp.StatusCode)
	}

	// 3. Rotating/sealing the main segment immediately revokes seg1Token.
	if _, err := eng.RotateNow(context.Background(), "security_check", true); err != nil {
		t.Fatalf("RotateNow: %v", err)
	}
	resp, raw = ipcDoWithToken(t, ipcInfo.Addr, seg1Token, http.MethodGet, "/v1/status", nil, nil)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(raw), "segment_sealed") {
		t.Fatalf("expected rotated segment token to fail with 403 segment_sealed, got %d %s", resp.StatusCode, string(raw))
	}

	// 4. Honest same-account local file boundary report.
	resp, raw = ipcDoWithToken(t, ipcInfo.Addr, taskGrant2.Token, http.MethodGet, "/v1/actions", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/actions failed: %d", resp.StatusCode)
	}
	var cat model.ActionCatalogResponse
	_ = json.Unmarshal(raw, &cat)
	expectedFileMode := "0600"
	if runtime.GOOS == "windows" {
		// Windows enforces local file permissions via ACLs rather than POSIX mode bits;
		// Go's os.Stat synthesizes 0666/0444. Verify honest reporting against os.Stat
		// on Windows while keeping strict 0600 enforcement on Unix/macOS (D158).
		st, statErr := os.Stat(eng.ipcPath)
		if statErr != nil {
			t.Fatalf("stat ipc.json: %v", statErr)
		}
		expectedFileMode = fmt.Sprintf("%04o", st.Mode().Perm())
	}
	if cat.SameAccountBoundary.OSLevelSandbox || !cat.SameAccountBoundary.SameUIDReadable ||
		cat.SameAccountBoundary.FileMode != expectedFileMode || strings.TrimSpace(cat.SameAccountBoundary.BoundaryNote) == "" {
		t.Fatalf("unexpected same-account boundary disclosure (want FileMode=%q): %+v", expectedFileMode, cat.SameAccountBoundary)
	}
}

// TestV272EquivalentExecutionAcrossCLIViewBatchPTCReflex runs identical operations
// (history.search, reminder.pause, config.set) across CLI, App View, Batch, PTC, and
// Reflex Rule callers, verifying identical outcomes/events when permitted and zero
// side effects when unauthorized or revoked mid-batch.
func TestV272EquivalentExecutionAcrossCLIViewBatchPTCReflex(t *testing.T) {
	type entryKind string
	const (
		viaCLI    entryKind = "cli"
		viaView   entryKind = "view"
		viaBatch  entryKind = "batch"
		viaPTC    entryKind = "ptc"
		viaReflex entryKind = "reflex"
	)

	entries := []struct {
		kind       entryKind
		wantSource string
	}{
		{viaCLI, "cli"},
		{viaView, "view:settings-schedule"},
		{viaBatch, "view:batch-panel"},
		{viaPTC, "reflex:ptc-runner"},
		{viaReflex, "reflex:daily-rule"},
	}

	for _, entry := range entries {
		t.Run("permitted_"+string(entry.kind), func(t *testing.T) {
			dir := t.TempDir()
			cfg := model.DefaultConfig(dir)
			cfg.Dream.Enabled = false
			factory := newFakeACPFactory()
			eng, err := NewEngine(EngineOptions{
				Config:         cfg,
				NewACPClient:   factory.New,
				Browser:        &fakeBrowser{},
				DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
			})
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}
			if err := eng.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer func() { _ = eng.Close() }()

			if _, err := eng.history.Append(model.SpeakerMaster, "明天八点提醒我复盘接口", "seg-0001", ""); err != nil {
				t.Fatalf("seed history: %v", err)
			}
			rem, err := eng.store.AddReminder("复盘接口", time.Now().Add(2*time.Hour), "")
			if err != nil {
				t.Fatalf("seed reminder: %v", err)
			}

			evCh, unsub := eng.Subscribe()
			defer unsub()

			allowed := []model.ActionName{
				model.ActionHistorySearch,
				model.ActionReminderList,
				model.ActionReminderPause,
				model.ActionConfigSet,
			}
			addr := eng.IPCInfo().Addr
			dark := "dark"
			configParams, _ := json.Marshal(model.ConfigSetRequest{Theme: &dark})
			searchParams, _ := json.Marshal(map[string]any{"query": "复盘", "limit": 5})

			var gotSource string
			switch entry.kind {
			case viaCLI:
				resp, raw := ipcDoWithToken(t, addr, eng.IPCInfo().Token, http.MethodGet, "/v1/history/search?q=复盘", nil, nil)
				if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), "复盘接口") {
					t.Fatalf("cli search failed: %d %s", resp.StatusCode, string(raw))
				}
				resp, _ = ipcDoWithToken(t, addr, eng.IPCInfo().Token, http.MethodPost, "/v1/reminders/"+rem.ID+"/pause", nil, nil)
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("cli pause failed: %d", resp.StatusCode)
				}
				resp, raw = ipcDoWithToken(t, addr, eng.IPCInfo().Token, http.MethodPost, "/v1/config", model.ConfigSetRequest{Theme: &dark}, nil)
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("cli config set failed: %d %s", resp.StatusCode, string(raw))
				}
				var inv model.ActionInvokeResponse
				_ = json.Unmarshal(raw, &inv)
				gotSource = inv.Source

			case viaView:
				g, _ := eng.Auth().IssueViewGrant("settings-schedule", "", allowed, nil)
				for _, step := range []model.ActionInvokeRequest{
					{Action: model.ActionHistorySearch, Params: searchParams},
					{Action: model.ActionReminderPause, TargetID: rem.ID},
					{Action: model.ActionConfigSet, Params: configParams},
				} {
					resp, raw := ipcDoWithToken(t, addr, g.Token, http.MethodPost, "/v1/actions/invoke", step, nil)
					if resp.StatusCode != http.StatusOK {
						t.Fatalf("view invoke %s failed: %d %s", step.Action, resp.StatusCode, string(raw))
					}
					var inv model.ActionInvokeResponse
					_ = json.Unmarshal(raw, &inv)
					gotSource = inv.Source
				}

			case viaBatch:
				g, _ := eng.Auth().IssueViewGrant("batch-panel", "", allowed, nil)
				resp, raw := ipcDoWithToken(t, addr, g.Token, http.MethodPost, "/v1/actions/batch", map[string]any{
					"steps": []model.ActionInvokeRequest{
						{ID: "s1", Action: model.ActionHistorySearch, Params: searchParams},
						{ID: "s2", Action: model.ActionReminderPause, TargetID: rem.ID},
						{ID: "s3", Action: model.ActionConfigSet, Params: configParams},
					},
				}, nil)
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("batch failed: %d %s", resp.StatusCode, string(raw))
				}
				var steps []model.ActionStepResult
				_ = json.Unmarshal(raw, &steps)
				if len(steps) != 3 || !steps[0].OK || !steps[1].OK || !steps[2].OK {
					t.Fatalf("unexpected batch results: %+v", steps)
				}
				gotSource = steps[2].Source

			case viaPTC:
				g, _ := eng.Auth().IssueReflexGrant("ptc-runner", "", allowed, nil)
				// Step 1: query reminders; Step 2: pause discovered active reminder; Step 3: set theme.
				r1, err1 := eng.ExecuteAction(context.Background(), g.Identity, model.ActionInvokeRequest{Action: model.ActionHistorySearch, Params: searchParams})
				if err1 != nil || len(r1.Data.([]model.HistorySearchHit)) != 1 {
					t.Fatalf("ptc step 1 search failed: %v %+v", err1, r1)
				}
				r2, err2 := eng.ExecuteAction(context.Background(), g.Identity, model.ActionInvokeRequest{Action: model.ActionReminderList})
				if err2 != nil {
					t.Fatalf("ptc step 2 list failed: %v", err2)
				}
				items := r2.Data.([]model.Reminder)
				if _, err3 := eng.ExecuteAction(context.Background(), g.Identity, model.ActionInvokeRequest{Action: model.ActionReminderPause, TargetID: items[0].ID}); err3 != nil {
					t.Fatalf("ptc step 3 pause failed: %v", err3)
				}
				r4, err4 := eng.ExecuteAction(context.Background(), g.Identity, model.ActionInvokeRequest{Action: model.ActionConfigSet, Params: configParams})
				if err4 != nil {
					t.Fatalf("ptc step 4 config failed: %v", err4)
				}
				gotSource = r4.Source

			case viaReflex:
				g, _ := eng.Auth().IssueReflexGrant("daily-rule", "", allowed, []string{rem.ID})
				if _, err1 := eng.ExecuteAction(context.Background(), g.Identity, model.ActionInvokeRequest{Action: model.ActionHistorySearch, Params: searchParams}); err1 != nil {
					t.Fatalf("reflex search failed: %v", err1)
				}
				if _, err2 := eng.ExecuteAction(context.Background(), g.Identity, model.ActionInvokeRequest{Action: model.ActionReminderPause, TargetID: rem.ID}); err2 != nil {
					t.Fatalf("reflex pause failed: %v", err2)
				}
				r3, err3 := eng.ExecuteAction(context.Background(), g.Identity, model.ActionInvokeRequest{Action: model.ActionConfigSet, Params: configParams})
				if err3 != nil {
					t.Fatalf("reflex config failed: %v", err3)
				}
				gotSource = r3.Source
			}

			if gotSource != entry.wantSource {
				t.Fatalf("source mismatch: got %q want %q", gotSource, entry.wantSource)
			}
			afterRem, found, _ := eng.store.GetReminder(rem.ID)
			if !found || afterRem.Status != model.ReminderPaused {
				t.Fatalf("expected paused reminder across %s, got %+v", entry.kind, afterRem)
			}
			if eng.getConfig().Theme != "dark" {
				t.Fatalf("expected theme=dark across %s, got %q", entry.kind, eng.getConfig().Theme)
			}

			// Must emit exactly 1 EventReminderChanged and 1 EventConfigChanged, and 0 ACP prompts.
			var remEvents, cfgEvents int
			drain := true
			for drain {
				select {
				case ev := <-evCh:
					if ev.Kind == model.EventReminderChanged {
						remEvents++
					}
					if ev.Kind == model.EventConfigChanged {
						cfgEvents++
					}
				default:
					drain = false
				}
			}
			if remEvents != 1 || cfgEvents != 1 {
				t.Fatalf("%s event counts: reminder=%d config=%d (want 1, 1)", entry.kind, remEvents, cfgEvents)
			}
			if len(factory.allPrompts()) != 0 {
				t.Fatalf("%s unexpectedly triggered ACP inference", entry.kind)
			}
		})
	}

	// Unauthorized & composite escalation check: read-only grant attempting reminder.pause and config.set
	// via direct invoke, Batch, and PTC must produce zero writes and zero domain events.
	t.Run("denied_zero_writes_and_events", func(t *testing.T) {
		dir := t.TempDir()
		cfg := model.DefaultConfig(dir)
		cfg.Dream.Enabled = false
		eng, _ := NewEngine(EngineOptions{
			Config:         cfg,
			NewACPClient:   newFakeACPFactory().New,
			Browser:        &fakeBrowser{},
			DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
		})
		_ = eng.Start(context.Background())
		defer func() { _ = eng.Close() }()

		rem, _ := eng.store.AddReminder("保持活跃", time.Now().Add(time.Hour), "")
		evCh, unsub := eng.Subscribe()
		defer unsub()

		readOnlyView, _ := eng.Auth().IssueViewGrant("external-widget", "", []model.ActionName{model.ActionHistoryRecent}, nil)
		dark := "dark"
		cfgRaw, _ := json.Marshal(model.ConfigSetRequest{Theme: &dark})

		resp, _ := ipcDoWithToken(t, eng.IPCInfo().Addr, readOnlyView.Token, http.MethodPost, "/v1/actions/batch", map[string]any{
			"steps": []model.ActionInvokeRequest{
				{ID: "1", Action: model.ActionHistoryRecent},
				{ID: "2", Action: model.ActionReminderPause, TargetID: rem.ID},
				{ID: "3", Action: model.ActionConfigSet, Params: cfgRaw},
			},
			"continue_on_error": true,
		}, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("batch HTTP status=%d", resp.StatusCode)
		}

		checkRem, _, _ := eng.store.GetReminder(rem.ID)
		if checkRem.Status != model.ReminderActive || eng.getConfig().Theme != "system" {
			t.Fatalf("unauthorized batch mutated state: rem=%s theme=%s", checkRem.Status, eng.getConfig().Theme)
		}
		select {
		case ev := <-evCh:
			t.Fatalf("unauthorized batch emitted unexpected event: %+v", ev)
		default:
		}

		// Revoking first view grant for "external-widget" must reject g1 while allowing a re-issued g2 for the same ID,
		// and an unregistered forged CallerIdentity without a registered GrantID must fail closed.
		eng.Auth().RevokeScopedToken(readOnlyView.Token)
		if _, execErr := eng.ExecuteAction(context.Background(), readOnlyView.Identity, model.ActionInvokeRequest{Action: model.ActionHistoryRecent}); execErr == nil || execErr.Code != "credential_revoked" {
			t.Fatalf("expected revoked grant to fail with credential_revoked, got %+v", execErr)
		}
		reissuedView, _ := eng.Auth().IssueViewGrant("external-widget", "", []model.ActionName{model.ActionHistoryRecent}, nil)
		if _, execErr := eng.ExecuteAction(context.Background(), reissuedView.Identity, model.ActionInvokeRequest{Action: model.ActionHistoryRecent}); execErr != nil {
			t.Fatalf("expected re-issued grant for same view ID to succeed, got %+v", execErr)
		}
		forged := model.CallerIdentity{Kind: model.CallerReflexRule, ID: "forged", AllowedActions: []model.ActionName{model.ActionHistoryRecent}}
		if _, execErr := eng.ExecuteAction(context.Background(), forged, model.ActionInvokeRequest{Action: model.ActionHistoryRecent}); execErr == nil || execErr.Code != "credential_unknown" {
			t.Fatalf("expected unregistered CallerIdentity to fail closed with credential_unknown, got %+v", execErr)
		}
	})
}

type transientFailNewSessionRunner struct {
	acpclient.SessionRunner
	failNewSession *atomic.Bool
}

func (r *transientFailNewSessionRunner) NewSession(ctx context.Context, cwd, modelID, effort string) (string, error) {
	if r.failNewSession.Load() {
		return "", context.DeadlineExceeded
	}
	return r.SessionRunner.NewSession(ctx, cwd, modelID, effort)
}

// TestPR45ReviewBoundaryRegressions covers all five boundary invariants from PR #45 review:
// 1. Caller-supplied Workspace cannot override server-authoritative task workspace or access unbound tasks.
// 2. Disjoint child-scope project attenuation retains RestrictProjects=true (zero allowed projects, never wildcard).
// 3. Untagged private main messages (msgWS=="") remain hidden from project-scoped segments, views, and ?workspace queries.
// 4. POST /v1/actions/batch and /v1/actions/invoke reject spoofed HTTP headers even when body claims are omitted or benign, and propagate X-Dorothy-Workspace.
// 5. Transient rotation / NewSession failure after RestoreSession failure does not brick main recovery with premature SealSegment.
func TestPR45ReviewBoundaryRegressions(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	factory := newFakeACPFactory()
	var failNewSess atomic.Bool
	eng, err := NewEngine(EngineOptions{
		Config: cfg,
		NewACPClient: func() acpclient.SessionRunner {
			return &transientFailNewSessionRunner{SessionRunner: factory.New(), failNewSession: &failNewSess}
		},
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Seed an untagged private main message plus a tagged proj-dorothy message and tasks in proj-other & unbound.
	msgPrivate, err := eng.history.Append(model.SpeakerMaster, "私人主线日记内容", "seg-0001", "")
	if err != nil {
		t.Fatalf("append msgPrivate: %v", err)
	}
	msgProjA, err := eng.history.Append(model.SpeakerMaster, "项目A公开纪要", "seg-0001", "")
	if err != nil {
		t.Fatalf("append msgProjA: %v", err)
	}
	eng.TagMessageWorkspace(msgProjA.ID, "proj-dorothy")

	eng.RegisterTask(model.ManagedTask{ID: "task-other", Workspace: "proj-other", Title: "跨项目任务"})
	eng.RegisterTask(model.ManagedTask{ID: "task-unbound", Workspace: "", Title: "未归属全局任务"})

	branchScope := model.DefaultSegmentScope(model.SegmentRoleBranch, "proj-dorothy", "")
	branchGrant, _ := eng.Auth().IssueSegmentAttempt("seg-branch-a", "att-1", branchScope)
	addr := eng.IPCInfo().Addr

	// (1) Passing X-Dorothy-Workspace: proj-dorothy or ?workspace=proj-dorothy must NOT bypass task-other's real proj-other workspace
	// or allow a project-restricted caller to access an unbound task.
	for _, path := range []string{
		"/v1/tasks/task-other",
		"/v1/tasks/task-other/complete",
		"/v1/tasks/task-unbound",
	} {
		method := http.MethodGet
		if strings.HasSuffix(path, "/complete") {
			method = http.MethodPost
		}
		resp, raw := ipcDoWithToken(t, addr, branchGrant.Token, method, path+"?workspace=proj-dorothy", nil, map[string]string{
			"X-Dorothy-Workspace": "proj-dorothy",
		})
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(raw), "workspace_out_of_scope") {
			t.Fatalf("expected 403 workspace_out_of_scope on %s %s, got %d %s", method, path, resp.StatusCode, string(raw))
		}
	}

	// (2) Disjoint child-scope project attenuation must result in zero allowed projects (RestrictProjects=true), never wildcard.
	disjointChild := model.AttenuateSegmentScope(branchScope, model.SegmentScope{
		Role:            model.SegmentRoleBranch,
		Workspace:       "proj-other",
		AllowedProjects: []string{"proj-other"},
		AllowedActions:  []model.ActionName{model.ActionHistoryGet, model.ActionHistoryRecent, model.ActionTaskGet},
	}, "seg-branch-a")
	if !disjointChild.IsProjectRestricted() || len(disjointChild.AllowedProjects) != 0 {
		t.Fatalf("expected disjoint attenuation to remain project-restricted with 0 projects, got %+v", disjointChild)
	}
	disjointGrant, _ := eng.Auth().IssueSegmentAttempt("seg-disjoint", "att-1", disjointChild)
	resp, _ := ipcDoWithToken(t, addr, disjointGrant.Token, http.MethodGet, "/v1/history/msg/"+url.PathEscape(msgProjA.ID), nil, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("disjoint child scope unexpectedly accessed proj-dorothy message: status=%d", resp.StatusCode)
	}

	// (3) Untagged private main messages must NOT leak to project-scoped segments, workspace-bound views, or ?workspace queries.
	resp, _ = ipcDoWithToken(t, addr, branchGrant.Token, http.MethodGet, "/v1/history/msg/"+url.PathEscape(msgPrivate.ID), nil, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("project-scoped branch leaked untagged private message: status=%d", resp.StatusCode)
	}
	resp, raw := ipcDoWithToken(t, addr, branchGrant.Token, http.MethodGet, "/v1/history/recent", nil, nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), "私人主线日记内容") {
		t.Fatalf("project-scoped history.recent leaked untagged private message: %d %s", resp.StatusCode, string(raw))
	}
	scopedView, _ := eng.Auth().IssueViewGrant("proj-panel", "proj-dorothy", []model.ActionName{model.ActionHistorySearch}, nil)
	searchRaw, _ := json.Marshal(map[string]any{"query": "私人", "limit": 5})
	resp, raw = ipcDoWithToken(t, addr, scopedView.Token, http.MethodPost, "/v1/actions/invoke", model.ActionInvokeRequest{
		Action: model.ActionHistorySearch, Params: searchRaw,
	}, nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), "私人主线日记内容") {
		t.Fatalf("workspace-scoped view leaked untagged private message: %d %s", resp.StatusCode, string(raw))
	}

	// (4) POST /v1/actions/batch and /v1/actions/invoke must reject spoofed HTTP headers (even if step body sets benign claimed_caller)
	// and propagate X-Dorothy-Workspace across steps.
	resp, raw = ipcDoWithToken(t, addr, branchGrant.Token, http.MethodPost, "/v1/actions/batch", map[string]any{
		"steps": []model.ActionInvokeRequest{
			{ID: "1", Action: model.ActionStatusGet, ClaimedCaller: "segment_attempt"},
		},
	}, map[string]string{"X-Dorothy-Caller": "owner_client"})
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(raw), "identity_spoof_rejected") {
		t.Fatalf("expected batch header spoof to fail with 403 identity_spoof_rejected, got %d %s", resp.StatusCode, string(raw))
	}
	unscopedView, _ := eng.Auth().IssueViewGrant("global-panel", "", []model.ActionName{model.ActionHistoryRecent}, nil)
	resp, raw = ipcDoWithToken(t, addr, unscopedView.Token, http.MethodPost, "/v1/actions/batch", map[string]any{
		"steps": []model.ActionInvokeRequest{{ID: "1", Action: model.ActionHistoryRecent}},
	}, map[string]string{"X-Dorothy-Workspace": "proj-dorothy"})
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), "私人主线日记内容") {
		t.Fatalf("expected batch X-Dorothy-Workspace header to filter untagged messages, got %d %s", resp.StatusCode, string(raw))
	}

	// (5) Transient NewSession failure after RestoreSession failure must not permanently brick main recovery with 403 segment_sealed.
	evCh, unsub := eng.Subscribe()
	defer unsub()
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "第一轮正常建立会话"}); err != nil {
		t.Fatalf("Send turn 1: %v", err)
	}
	waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot
	})

	// Simulate idle process exit followed by RestoreSession failure AND a transient NewSession failure on the first retry.
	eng.acpMu.Lock()
	_ = eng.closeACPClientLocked()
	eng.acpMu.Unlock()
	factory.mu.Lock()
	factory.failRestore = true
	factory.mu.Unlock()
	failNewSess.Store(true)

	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "第二轮遭遇恢复与建会话瞬时故障"}); err != nil {
		t.Fatalf("Send turn 2: %v", err)
	}
	waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventError && strings.Contains(ev.Error, "create new session")
	})

	// Clear transient NewSession error: turn 3 must self-heal cleanly into a rotated segment without 403 segment_sealed.
	failNewSess.Store(false)

	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "第三轮自动自愈恢复"}); err != nil {
		t.Fatalf("Send turn 3: %v", err)
	}
	waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot
	})
}
