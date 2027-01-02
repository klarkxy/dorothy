package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/core"
	"dorothy/internal/model"
)

func p220DesktopWaitCond(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func p220HTTPDo(t *testing.T, addr, token, method, path string, body any) (*http.Response, []byte) {
	t.Helper()
	var reqBody *strings.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, path, err)
		}
		reqBody = strings.NewReader(string(b))
	} else {
		reqBody = strings.NewReader("")
	}
	req, err := http.NewRequest(method, addr+path, reqBody)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("http %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var buf []byte
	tmp := make([]byte, 4096)
	for {
		n, rErr := resp.Body.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
		}
		if rErr != nil {
			break
		}
	}
	return resp, buf
}

// TestP220_DesktopIntegratedAcceptanceAndAC8Regression exercises the integrated
// P2-14/15/16 desktop runtime on a real headless Core from a fresh empty data dir:
//   - P1 AC-8 & V2-01 & V2-44: native chat + WebView-hosted Settings/Memory/Schedule/Kanban
//     side apps, pin/switch/narrow-screen draft & scroll preservation (V2-08, V2-14),
//     and degraded recovery fallback when WebView is unavailable
//   - V2-15 & V2-16 & V2-20: shared Settings & Kanban task cancel path without model wakeup
//   - V2-45 & V2-46 & V2-49: Core stop -> desktop offline preserving local draft ->
//     same-version Core restart -> automatic reconnect to new InstanceID & catch-up
func TestP220_DesktopIntegratedAcceptanceAndAC8Regression(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()

	// 1. Fresh empty data directory -> real local Core (no GUI/model needed).
	eng1, _, err := core.StartLocal(ctx, core.LocalOptions{
		DataDir: dataDir,
	})
	if err != nil {
		t.Fatalf("StartLocal eng1: %v", err)
	}
	t.Cleanup(func() { _ = eng1.Close() })
	firstInstance := eng1.InstanceID()

	// Seed a real task and a reminder on Core so all 4 built-in system WebView apps have live facts.
	repoDir := filepath.Join(dataDir, "repo-p220")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	info1 := eng1.IPCInfo()
	tResp, tRaw := p220HTTPDo(t, info1.Addr, info1.Token, http.MethodPost, "/v1/tasks", model.TaskCreateRequest{
		ID:       "task-p220-board",
		Title:    "看板集成验收任务",
		RootPath: repoDir,
	})
	if tResp.StatusCode != http.StatusCreated {
		t.Fatalf("create task-p220-board: %d %s", tResp.StatusCode, string(tRaw))
	}
	rResp, rRaw := p220HTTPDo(t, info1.Addr, info1.Token, http.MethodPost, "/v1/reminders", model.ReminderAddRequest{
		Text: "桌面集成复测提醒",
		When: "+2h",
	})
	if rResp.StatusCode != http.StatusCreated {
		t.Fatalf("create reminder: %d %s", rResp.StatusCode, string(rRaw))
	}

	// 2. Attach desktop client via RemoteBridge.
	rb, err := NewRemoteBridge(t.Context(), RemoteBridgeOptions{
		DataDir:           dataDir,
		ClientID:          "desktop-p220-acc",
		Kind:              model.ClientKindDesktop,
		ReconnectInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewRemoteBridge: %v", err)
	}
	defer func() { _ = rb.Close() }()

	st := NewState(rb)
	fakeWV := NewFakeWebViewBackend()
	st.SetWebViewBackend(fakeWV)
	defer st.Shutdown()

	evCh, unsub := rb.Subscribe()
	defer unsub()
	go func() {
		for ev := range evCh {
			if st.ApplyEvent(ev) {
				st.Hydrate(rb.Snapshot())
			}
		}
	}()

	// 3. AC-8 / V2-44 / V2-14: Open all 4 built-in WebView system apps, pin/switch,
	//    and verify narrow-screen return preserves chat draft, attachment, and scroll!
	notePath := filepath.Join(t.TempDir(), "p220-narrow-note.md")
	st.SetChatDraft("p2-20 desktop draft across narrow return and core restart")
	st.AddAttachments([]string{notePath}, attachFile)
	st.mu.Lock()
	st.chatFollowEnd = false
	st.chatScrollSavedRow = 3
	st.mu.Unlock()

	for _, appID := range []string{SystemAppSettingsID, SystemAppMemoryID, SystemAppScheduleID, SystemAppBoardID} {
		snap, openErr := st.OpenSystemApp(appID)
		if openErr != nil {
			t.Fatalf("OpenSystemApp(%s) failed: %v", appID, openErr)
		}
		if snap.AppID != appID || snap.ViewID == "" {
			t.Fatalf("unexpected open snapshot for %s: %+v", appID, snap)
		}
	}

	// Pin Settings and switch to Schedule -> render narrow 460x780 frame -> return to chat.
	if _, err := st.OpenSystemApp(SystemAppSettingsID); err != nil {
		t.Fatalf("OpenSystemApp settings: %v", err)
	}
	if err := st.Sidebar().PinApp(SystemAppSettingsID); err != nil {
		t.Fatalf("PinApp settings: %v", err)
	}
	if _, err := st.OpenSystemApp(SystemAppScheduleID); err != nil {
		t.Fatalf("OpenSystemApp schedule: %v", err)
	}

	tt := ui.NewTester(st.Render, 460, 780)
	tt.Frame()
	if err := tt.Click("返回对话"); err != nil {
		t.Fatalf("click 返回对话 on narrow screen: %v", err)
	}
	tt.Frame()

	if st.ChatDraft() != "p2-20 desktop draft across narrow return and core restart" {
		t.Fatalf("V2-08/AC-8 chat draft lost after narrow return: %q", st.ChatDraft())
	}
	st.mu.Lock()
	gotAttach := append([]ComposerAttachment(nil), st.attachments...)
	gotFollow := st.chatFollowEnd
	gotScroll := st.chatScrollSavedRow
	st.mu.Unlock()
	if len(gotAttach) != 1 || gotAttach[0].Path != notePath {
		t.Fatalf("V2-08 attachment lost on narrow return: %+v", gotAttach)
	}
	if gotFollow || gotScroll != 3 {
		t.Fatalf("V2-08 scroll state not preserved: follow=%v row=%d", gotFollow, gotScroll)
	}

	// 4. V2-16 / V2-20: Immediate task cancel via Core shared path without model wakeup.
	cResp, cRaw := p220HTTPDo(t, info1.Addr, info1.Token, http.MethodPost, "/v1/tasks/task-p220-board/cancel", map[string]string{
		"reason": "master_cancelled_from_board",
	})
	if cResp.StatusCode != http.StatusOK {
		t.Fatalf("V2-20 task cancel failed: %d %s", cResp.StatusCode, string(cRaw))
	}

	// 5. V2-44: Degraded WebView unavailable fallback keeps Core alive and shows minimal recovery path.
	stDegraded := NewState(rb)
	stDegraded.SetWebViewBackend(UnavailableWebViewBackend{Reason: "webview2_missing_in_ci"})
	defer stDegraded.Shutdown()
	if _, err := stDegraded.OpenSystemApp(SystemAppSettingsID); err != nil {
		t.Fatalf("V2-44 degraded OpenSystemApp should enter fallback without fatal error: %v", err)
	}
	ttDeg := ui.NewTester(stDegraded.Render, 960, 720)
	ttDeg.Frame()
	if stDegraded.Sidebar().Snapshot().ActiveAppID != SystemAppSettingsID {
		t.Fatalf("V2-44 expected degraded fallback side pane open for settings")
	}

	// 6. V2-45 / V2-49: Core stop -> desktop enters core_offline preserving draft ->
	//    same-version Core restart -> desktop reconnects to new InstanceID cleanly!
	if err := eng1.Close(); err != nil {
		t.Fatalf("Close eng1: %v", err)
	}
	p220DesktopWaitCond(t, 3*time.Second, "desktop enters core_offline after Core stop", func() bool {
		return !rb.Connected() && st.CoreOffline()
	})
	if st.ChatDraft() != "p2-20 desktop draft across narrow return and core restart" {
		t.Fatalf("V2-49 desktop lost unsent draft while Core offline: %q", st.ChatDraft())
	}

	eng2, _, err := core.StartLocal(ctx, core.LocalOptions{
		DataDir: dataDir,
	})
	if err != nil {
		t.Fatalf("StartLocal eng2: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	p220DesktopWaitCond(t, 4*time.Second, "desktop reconnects to restarted Core eng2", func() bool {
		return rb.Connected() && rb.InstanceID() == eng2.InstanceID() && rb.InstanceID() != firstInstance
	})
	snapAfterRestart := rb.Snapshot()
	st.Hydrate(snapAfterRestart)
	if st.ErrorBanner() != "" {
		t.Fatalf("expected stale core_offline banner cleared after reconnect, got %q", st.ErrorBanner())
	}
	// Verify cancelled task did NOT resurface and reminder was NOT duplicated across Core restart.
	if len(snapAfterRestart.Reminders) != 1 {
		t.Fatalf("V2-33/V2-45 expected exactly 1 persisted reminder across restart, got %d", len(snapAfterRestart.Reminders))
	}
	info2 := eng2.IPCInfo()
	gResp, gRaw := p220HTTPDo(t, info2.Addr, info2.Token, http.MethodGet, "/v1/tasks/task-p220-board", nil)
	if gResp.StatusCode != http.StatusOK || !strings.Contains(string(gRaw), `"cancelled"`) {
		t.Fatalf("V2-68/V2-20 cancelled task did not stay cancelled across Core restart: %d %s", gResp.StatusCode, string(gRaw))
	}
}

// TestP220_WritingCollabUniversalObserveAndAppContextIntegration verifies the
// integrated P2-18 + P2-19 writing collaboration contract on the merged P2 build:
//   - V2-22: continuous local editing & unrelated chat -> 0 App Context calls / 0 screenshots
//   - V2-17: frozen selection does not drift when user switches document/tab
//   - V2-18: owner edits during model flight -> conflict preserves dirty draft, never overwrites
func TestP220_WritingCollabUniversalObserveAndAppContextIntegration(t *testing.T) {
	ctx := context.Background()
	st, _, _, _, ctxCoord, collabCoord, ed, providerCalls, _ := setupP219WritingHarness(t, true)

	// 1. V2-22: Continuous local editing & unrelated chitchat must produce ZERO App Context reads.
	ed.HumanEdit("doc:article-a", "para-2", "主人持续本地输入中的内容 A", "16")
	ed.HumanEdit("doc:article-a", "para-2", "主人持续本地输入中的内容 AB", "17")
	if _, err := ctxCoord.FreezeTargetForRequest(ctx, FreezeTargetRequest{
		RequestID:        "req-p220-chitchat",
		MessageText:      "今天天气真不错，聊点别的吧",
		Source:           TriggerMasterMessage,
		Caller:           ContextCallerMainTurn,
		AutoDetectDeixis: true,
	}); err != nil {
		t.Fatalf("V2-22 unrelated chitchat freeze: %v", err)
	}
	if providerCalls.Load() != 0 {
		t.Fatalf("V2-22 violated: local editing / unrelated chitchat invoked App Context %d times", providerCalls.Load())
	}

	// 2. V2-17: Deictic request freezes doc:article-a; switching doc + side tab does NOT drift target.
	frozen, err := ctxCoord.FreezeTargetForRequest(ctx, FreezeTargetRequest{
		RequestID:        "req-p220-collab-1",
		MessageText:      "把这里再精简一点",
		Source:           TriggerMasterMessage,
		Caller:           ContextCallerMainTurn,
		Need:             AppContextNeedBusinessRevision,
		AutoDetectDeixis: true,
	})
	if err != nil {
		t.Fatalf("V2-17 FreezeTargetForRequest: %v", err)
	}
	if frozen.ObjectID != "doc:article-a" {
		t.Fatalf("V2-17 expected frozen doc:article-a, got %+v", frozen)
	}
	ed.SwitchActiveDoc("doc:article-b")
	st.Sidebar().RegisterBuiltinSampleApps()
	if _, err := st.OpenSideApp(SampleAppBoardID); err != nil {
		t.Fatalf("OpenSideApp board: %v", err)
	}
	excerpt, err := ctxCoord.ReadFrozenSegment(ctx, frozen.RequestID, ReadSegmentOptions{
		Caller:      ContextCallerMainTurn,
		NeedExcerpt: true,
	})
	if err != nil || excerpt.ObjectID != "doc:article-a" || strings.Contains(excerpt.RawExcerpt, "文章 B") {
		t.Fatalf("V2-17 target drifted after doc/tab switch: err=%v excerpt=%+v", err, excerpt)
	}

	// 3. V2-18: Owner edits original doc while Dot prepares proposal -> version conflict
	//    preserves owner's latest dirty draft and returns explicit diff instead of overwriting!
	ed.HumanEdit("doc:article-a", "para-2", "主人在等待期间新改的定稿句子，绝不能被静默覆盖。", "18")
	applyRes, err := collabCoord.ApplyProposal(ctx, CollabApplyRequest{
		RequestID:       frozen.RequestID,
		Caller:          ContextCallerMainTurn,
		Target:          editorTargetAdapter{ed: ed},
		OriginalExcerpt: excerpt.RawExcerpt,
		ProposedText:    "Dot 的旧版本精简建议",
		PersistSave:     false,
	})
	if err != nil {
		t.Fatalf("V2-18 ApplyProposal conflict check returned unexpected error: %v", err)
	}
	if applyRes.Status != CollabStatusConflict || applyRes.Saved {
		t.Fatalf("V2-18 expected CollabStatusConflict preserving dirty draft, got %+v", applyRes)
	}
	if got := ed.Paragraph("doc:article-a", "para-2"); got != "主人在等待期间新改的定稿句子，绝不能被静默覆盖。" {
		t.Fatalf("V2-18 violated: owner dirty draft was overwritten: %q", got)
	}
}
