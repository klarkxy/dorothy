package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"dorothy/internal/acpclient"
	"dorothy/internal/browser"
	"dorothy/internal/model"
)

// --- Thread-safe test doubles (zero external network/subprocesses) ---

type promptRecord struct {
	SessionID    string
	Text         string
	Harness      model.HarnessKind
	CWD          string
	DorothyAddr  string
	DorothyToken string
	DorothyHome  string
	BinDir       string
}

type fakeACPFactory struct {
	mu          sync.Mutex
	nextSession int
	clients     []*fakeACPClient
	prompts     []promptRecord

	// Configurable behavior hooks.
	failRestore bool
	onPrompt    func(c *fakeACPClient, sessionID, text string, onEvent func(model.TurnEvent)) (string, error)
}

func newFakeACPFactory() *fakeACPFactory {
	return &fakeACPFactory{}
}

func (f *fakeACPFactory) New() acpclient.SessionRunner {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := &fakeACPClient{factory: f}
	f.clients = append(f.clients, c)
	return c
}

func (f *fakeACPFactory) allClients() []*fakeACPClient {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*fakeACPClient, len(f.clients))
	copy(out, f.clients)
	return out
}

func (f *fakeACPFactory) allPrompts() []promptRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]promptRecord, len(f.prompts))
	copy(out, f.prompts)
	return out
}

type fakeACPClient struct {
	factory *fakeACPFactory

	mu           sync.Mutex
	started      bool
	alive        bool
	closed       bool
	startOpts    acpclient.StartOptions
	newSessions  []string
	restoredIDs  []string
	cancelledIDs []string
}

var _ acpclient.SessionRunner = (*fakeACPClient)(nil)

func (c *fakeACPClient) Start(ctx context.Context, opts acpclient.StartOptions) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.started = true
	c.alive = true
	c.closed = false
	c.startOpts = opts
	return nil
}

func (c *fakeACPClient) NewSession(ctx context.Context, cwd, modelID, effort string) (string, error) {
	c.factory.mu.Lock()
	c.factory.nextSession++
	sid := fmt.Sprintf("acp-sess-%03d", c.factory.nextSession)
	c.factory.mu.Unlock()

	c.mu.Lock()
	c.newSessions = append(c.newSessions, sid)
	c.mu.Unlock()
	return sid, nil
}

func (c *fakeACPClient) RestoreSession(ctx context.Context, sessionID, cwd, modelID, effort string) (string, error) {
	c.factory.mu.Lock()
	fail := c.factory.failRestore
	c.factory.mu.Unlock()

	c.mu.Lock()
	c.restoredIDs = append(c.restoredIDs, sessionID)
	c.mu.Unlock()

	if fail {
		return "", errors.New("fake restore failed")
	}
	return acpclient.RestoreMethodResume, nil
}

func (c *fakeACPClient) Prompt(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
	c.mu.Lock()
	opts := c.startOpts
	c.mu.Unlock()

	c.factory.mu.Lock()
	c.factory.prompts = append(c.factory.prompts, promptRecord{
		SessionID:    sessionID,
		Text:         text,
		Harness:      opts.Config.Kind,
		CWD:          opts.CWD,
		DorothyAddr:  opts.DorothyAddr,
		DorothyToken: opts.DorothyToken,
		DorothyHome:  opts.DorothyHome,
		BinDir:       opts.DorothyBinDir,
	})
	handler := c.factory.onPrompt
	c.factory.mu.Unlock()

	if handler != nil {
		return handler(c, sessionID, text, onEvent)
	}

	if strings.Contains(text, "[INTERNAL_HANDOFF_REQUEST") {
		if onEvent != nil {
			onEvent(model.TurnEvent{
				Type: model.TurnEventTextDelta,
				Text: "## 当前目标与时间节点\n跟进咖啡偏好与测试计划\n## 已定方案与未完成事项\n无\n## 尚未写入约定的临时偏好或细节\n无\n## 待跟进线索\n咖啡",
			})
		}
		return "end_turn", nil
	}

	if onEvent != nil {
		onEvent(model.TurnEvent{
			Type: model.TurnEventTextDelta,
			Text: "收到，已经处理好了。",
		})
	}
	return "end_turn", nil
}

func (c *fakeACPClient) Cancel(ctx context.Context, sessionID string) error {
	c.mu.Lock()
	c.cancelledIDs = append(c.cancelledIDs, sessionID)
	c.mu.Unlock()
	return nil
}

func (c *fakeACPClient) Capabilities() acpclient.Capabilities {
	return acpclient.Capabilities{
		ProtocolVersion: 1,
		AgentName:       "fake-acp",
		CanResume:       true,
		CanLoad:         true,
	}
}

func (c *fakeACPClient) Alive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.alive
}

func (c *fakeACPClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.alive = false
	c.closed = true
	return nil
}

type fakeBrowser struct {
	mu        sync.Mutex
	connected bool
	closed    bool
	requests  []model.BrowserActionRequest
	lastURL   string
}

var _ browser.BrowserController = (*fakeBrowser)(nil)

func (b *fakeBrowser) Execute(ctx context.Context, req model.BrowserActionRequest) (model.BrowserActionResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.requests = append(b.requests, req)
	if strings.EqualFold(req.Action, "close") {
		b.connected = false
		b.lastURL = ""
		return model.BrowserActionResponse{OK: true, Action: "close"}, nil
	}
	b.connected = true
	if req.URL != "" {
		b.lastURL = req.URL
	}
	return model.BrowserActionResponse{
		OK:      true,
		Action:  req.Action,
		URL:     b.lastURL,
		Title:   "Example Page",
		Content: "<external-content-deadbeef source=\"browser:navigate\" trust=\"untrusted\">\nHello Web\n</external-content-deadbeef>",
		Wrapped: true,
	}, nil
}

func (b *fakeBrowser) Connected() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.connected
}

func (b *fakeBrowser) Summary() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.connected {
		return "浏览器未启动"
	}
	if b.lastURL != "" {
		return "浏览器已打开：" + b.lastURL
	}
	return "浏览器已启动"
}

func (b *fakeBrowser) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.connected = false
	b.closed = true
	return nil
}

// --- Helpers ---

func waitForEvent(t *testing.T, ch <-chan model.Event, timeout time.Duration, match func(model.Event) bool) model.Event {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("event channel closed while waiting for event")
			}
			if match(ev) {
				return ev
			}
		case <-deadline:
			t.Fatalf("timed out after %v waiting for matching event", timeout)
		}
	}
}

func ipcDo(t *testing.T, info model.IPCInfo, method, path string, body any, withAuth bool) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, info.Addr+path, reader)
	if err != nil {
		t.Fatalf("new http request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if withAuth {
		req.Header.Set("Authorization", "Bearer "+info.Token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http %s %s failed: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return resp, raw
}

// --- Tests ---

func TestEngineMasterMessageStreamAndRestartRestore(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false

	factory1 := newFakeACPFactory()
	factory1.onPrompt = func(c *fakeACPClient, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
		onEvent(model.TurnEvent{Type: model.TurnEventToolStart, ToolCallID: "t1", ToolTitle: "dorothy status", ToolKind: "bash"})
		onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "早上好，"})
		onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "一切正常。"})
		return "end_turn", nil
	}

	eng1, err := NewEngine(EngineOptions{
		Config:            cfg,
		DorothyBinDir:     filepath.Join(dataDir, "bin"),
		NewACPClient:      factory1.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng1.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Verify workspace persona files and ipc.json exist.
	for _, fname := range []string{"AGENTS.md", "CLAUDE.md", "GEMINI.md"} {
		if _, err := os.Stat(filepath.Join(cfg.WorkspaceDir, fname)); err != nil {
			t.Fatalf("expected workspace file %s: %v", fname, err)
		}
	}
	ipcFile := filepath.Join(dataDir, "ipc.json")
	if _, err := os.Stat(ipcFile); err != nil {
		t.Fatalf("expected ipc.json to exist: %v", err)
	}

	evCh, unsub := eng1.Subscribe()
	defer unsub()

	if err := eng1.Send(model.Command{Kind: model.CmdSendMessage, Text: "你好，Dot"}); err != nil {
		t.Fatalf("CmdSendMessage: %v", err)
	}

	var sawDelta, sawTool, sawDone bool
	var dotMsg model.HistoryMessage
	deadline := time.After(5 * time.Second)
	for dotMsg.ID == "" {
		select {
		case ev := <-evCh:
			switch ev.Kind {
			case model.EventTurnDelta:
				sawDelta = true
			case model.EventTurnTool:
				sawTool = true
			case model.EventTurnDone:
				sawDone = true
			case model.EventMessageAdded:
				if ev.Message != nil && ev.Message.Speaker == model.SpeakerDot {
					dotMsg = *ev.Message
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for Dot reply")
		}
	}

	if !sawDelta || !sawTool || !sawDone {
		t.Fatalf("expected streaming events: delta=%v tool=%v done=%v", sawDelta, sawTool, sawDone)
	}
	if dotMsg.Text != "早上好，一切正常。" {
		t.Fatalf("unexpected dot reply text: %q", dotMsg.Text)
	}
	if !strings.Contains(dotMsg.ResultSummary, "dorothy status") {
		t.Fatalf("expected ResultSummary to record tool, got %q", dotMsg.ResultSummary)
	}

	snap1 := eng1.Snapshot()
	firstSessionID := snap1.Segment.ACPSessionID
	if firstSessionID == "" {
		t.Fatalf("expected ACPSessionID to be persisted")
	}

	// Verify Doro env vars were passed to the main ACP client.
	prompts1 := factory1.allPrompts()
	if len(prompts1) != 1 || prompts1[0].DorothyAddr == "" || prompts1[0].DorothyToken == "" {
		t.Fatalf("expected DOROTHY_ADDR/DOROTHY_TOKEN on main ACP client, got %+v", prompts1)
	}

	// Close Engine 1 -> ipc.json should be cleaned up.
	if err := eng1.Close(); err != nil {
		t.Fatalf("eng1.Close: %v", err)
	}
	if _, err := os.Stat(ipcFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ipc.json removed on Close, stat err=%v", err)
	}

	// Reopen Engine 2 on the same dataDir -> history restored and RestoreSession called!
	factory2 := newFakeACPFactory()
	eng2, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory2.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewEngine 2: %v", err)
	}
	if err := eng2.Start(context.Background()); err != nil {
		t.Fatalf("Start 2: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	snap2 := eng2.Snapshot()
	if len(snap2.Messages) != 2 {
		t.Fatalf("expected 2 persisted messages after restart, got %d", len(snap2.Messages))
	}

	evCh2, unsub2 := eng2.Subscribe()
	defer unsub2()

	if err := eng2.Send(model.Command{Kind: model.CmdSendMessage, Text: "继续聊刚才的"}); err != nil {
		t.Fatalf("CmdSendMessage 2: %v", err)
	}
	waitForEvent(t, evCh2, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot
	})

	clients2 := factory2.allClients()
	if len(clients2) != 1 {
		t.Fatalf("expected 1 ACP client after restore, got %d", len(clients2))
	}
	clients2[0].mu.Lock()
	restored := append([]string(nil), clients2[0].restoredIDs...)
	clients2[0].mu.Unlock()
	if len(restored) != 1 || restored[0] != firstSessionID {
		t.Fatalf("expected RestoreSession(%q), got %v", firstSessionID, restored)
	}

	// Verify restored turn did NOT re-inject <dorothy-memory> wakeup block.
	prompts2 := factory2.allPrompts()
	if len(prompts2) != 1 || strings.Contains(prompts2[0].Text, "<dorothy-memory") {
		t.Fatalf("expected restored turn without wakeup block, got %q", prompts2[0].Text)
	}
}

func TestEngineForcedRotationAndWakeup(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false

	factory := newFakeACPFactory()
	fb := &fakeBrowser{}

	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           fb,
		SchedulerInterval: 50 * time.Millisecond,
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

	// Turn 1: establish session and capture master message ID.
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "以后汇报一律先给一句话结论"}); err != nil {
		t.Fatalf("Send turn 1: %v", err)
	}
	masterEv := waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerMaster
	})
	waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot
	})

	segBefore := eng.Snapshot().Segment
	if segBefore.ACPSessionID == "" {
		t.Fatalf("expected session ID after turn 1")
	}

	// Simulate Dot saving an agreement, adding a reminder, and using the browser via IPC.
	info := eng.IPCInfo()
	resp, raw := ipcDo(t, info, http.MethodPost, "/v1/agreements", model.AgreementAddRequest{
		Text:        "汇报先给一句话结论",
		SourceMsgID: masterEv.Message.ID,
	}, true)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/agreements status=%d body=%s", resp.StatusCode, string(raw))
	}
	// Spike 3 §5.4: Dot's own IPC write must NOT trigger NeedsRotation.
	if eng.Snapshot().Segment.NeedsRotation {
		t.Fatalf("expected Dot's own IPC agreement write not to set NeedsRotation")
	}

	resp, raw = ipcDo(t, info, http.MethodPost, "/v1/reminders", model.ReminderAddRequest{
		Text: "下午三点开会",
		When: "+2h",
	}, true)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/reminders status=%d body=%s", resp.StatusCode, string(raw))
	}

	resp, raw = ipcDo(t, info, http.MethodPost, "/v1/browser/action", model.BrowserActionRequest{
		Action: "navigate",
		URL:    "https://example.com",
	}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/browser/action status=%d body=%s", resp.StatusCode, string(raw))
	}

	// Trigger forced rotation via IPC.
	resp, raw = ipcDo(t, info, http.MethodPost, "/v1/segment/rotate", model.RotateRequest{
		Reason: "verify_rotation",
		Force:  true,
	}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/segment/rotate status=%d body=%s", resp.StatusCode, string(raw))
	}
	var rotatedSeg model.SegmentState
	if err := json.Unmarshal(raw, &rotatedSeg); err != nil {
		t.Fatalf("unmarshal rotated segment: %v", err)
	}
	if !rotatedSeg.NeedsRotation || rotatedSeg.ACPSessionID != "" {
		t.Fatalf("expected NeedsRotation=true and cleared ACPSessionID, got %+v", rotatedSeg)
	}
	if !strings.Contains(rotatedSeg.HandoffSummary, "跟进咖啡偏好与测试计划") {
		t.Fatalf("expected handoff summary to be persisted, got %q", rotatedSeg.HandoffSummary)
	}
	// Browser MUST remain connected across ACP rotation (D33).
	if !fb.Connected() {
		t.Fatalf("expected browser to remain alive across segment rotation")
	}

	// Send turn 2 -> should open a NEW ACPSessionID with 3-tense <dorothy-memory>.
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "现在汇报一下状态"}); err != nil {
		t.Fatalf("Send turn 2: %v", err)
	}
	waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot
	})

	segAfter := eng.Snapshot().Segment
	if segAfter.ACPSessionID == "" || segAfter.ACPSessionID == segBefore.ACPSessionID {
		t.Fatalf("expected new ACPSessionID after rotation: before=%q after=%q", segBefore.ACPSessionID, segAfter.ACPSessionID)
	}
	if segAfter.SegmentID == segBefore.SegmentID {
		t.Fatalf("expected new SegmentID after rotation: before=%q after=%q", segBefore.SegmentID, segAfter.SegmentID)
	}

	prompts := factory.allPrompts()
	if len(prompts) < 3 {
		t.Fatalf("expected >= 3 prompts (turn1, handoff, turn2), got %d", len(prompts))
	}
	turn2Prompt := prompts[len(prompts)-1].Text
	for _, want := range []string{
		"<dorothy-memory",
		"跟进咖啡偏好与测试计划",
		"汇报先给一句话结论",
		"下午三点开会",
		"进行中",
		"https://example.com",
	} {
		if !strings.Contains(turn2Prompt, want) {
			t.Errorf("turn 2 wakeup prompt missing %q:\n%s", want, turn2Prompt)
		}
	}
	// Triggering turn 2 text must appear only once (excluded from RecentMessages).
	if strings.Count(turn2Prompt, "现在汇报一下状态") != 1 {
		t.Errorf("expected triggering message to appear exactly once in wakeup prompt, count=%d", strings.Count(turn2Prompt, "现在汇报一下状态"))
	}
}

func TestEngineReminderSchedulerFiresAndWakesDot(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false

	factory := newFakeACPFactory()
	factory.onPrompt = func(c *fakeACPClient, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
		if strings.Contains(text, "[internal-reminder]") {
			onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "到点了，记得喝水哦！"})
			return "end_turn", nil
		}
		onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "好的。"})
		return "end_turn", nil
	}

	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: 15 * time.Millisecond,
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

	info := eng.IPCInfo()
	resp, raw := ipcDo(t, info, http.MethodPost, "/v1/reminders", model.ReminderAddRequest{
		Text:           "喝水",
		When:           "+50ms",
		NeedsInference: true,
	}, true)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/reminders status=%d body=%s", resp.StatusCode, string(raw))
	}

	var gotNotif bool
	var proactiveMsg model.HistoryMessage
	deadline := time.After(5 * time.Second)
	for !gotNotif || proactiveMsg.ID == "" {
		select {
		case ev := <-evCh:
			if ev.Kind == model.EventReminderNotification && ev.Reminder != nil && ev.Reminder.Text == "喝水" {
				gotNotif = true
			}
			if ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot {
				proactiveMsg = *ev.Message
			}
		case <-deadline:
			t.Fatalf("timed out waiting for reminder notification (%v) and proactive message (%q)", gotNotif, proactiveMsg.ID)
		}
	}

	if proactiveMsg.Text != "到点了，记得喝水哦！" {
		t.Fatalf("unexpected proactive reminder reply: %q", proactiveMsg.Text)
	}

	// Verify reminder transitioned to ReminderFired in storage.
	resp, raw = ipcDo(t, info, http.MethodGet, "/v1/reminders?all=true", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/reminders status=%d", resp.StatusCode)
	}
	var rems []model.Reminder
	if err := json.Unmarshal(raw, &rems); err != nil {
		t.Fatalf("unmarshal reminders: %v", err)
	}
	if len(rems) != 1 || rems[0].Status != model.ReminderFired || rems[0].LastFiredAt.IsZero() {
		t.Fatalf("expected fired reminder with LastFiredAt, got %+v", rems)
	}
}

func TestEngineDreamTriggerAndCognitionVersionHistory(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false

	factory := newFakeACPFactory()
	factory.onPrompt = func(c *fakeACPClient, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
		if strings.Contains(text, "后台“做梦”反思任务") {
			onEvent(model.TurnEvent{
				Type: model.TurnEventTextDelta,
				Text: "```json\n{\"ops\":[{\"op\":\"update\",\"id\":\"c1\",\"text\":\"主人改喝拿铁而不是美式\",\"reason\":\"主人最新表达\"},{\"op\":\"add\",\"text\":\"主人习惯上午深度编码\",\"reason\":\"对话观察\"}],\"agreement_notes\":\"可确认汇报格式是否仍适用\"}\n```",
			})
			return "end_turn", nil
		}
		onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "记住了，你现在喜欢喝拿铁。"})
		return "end_turn", nil
	}

	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: 50 * time.Millisecond,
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

	info := eng.IPCInfo()
	// Seed initial cognition c1 (v1).
	resp, raw := ipcDo(t, info, http.MethodPost, "/v1/cognitions", model.CognitionAddRequest{
		Text:   "主人喜欢喝美式",
		Reason: "初始观察",
	}, true)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("seed cognition status=%d body=%s", resp.StatusCode, string(raw))
	}

	// Have one conversation turn so history has content for dream.
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "我最近改喝拿铁了，上午一般在写代码"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot
	})

	// Trigger dream via IPC.
	resp, raw = ipcDo(t, info, http.MethodPost, "/v1/dream/trigger", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/dream/trigger status=%d body=%s", resp.StatusCode, string(raw))
	}
	var dreamResp model.DreamTriggerResponse
	if err := json.Unmarshal(raw, &dreamResp); err != nil {
		t.Fatalf("unmarshal dream response: %v", err)
	}
	if !dreamResp.Triggered || dreamResp.Result == nil || len(dreamResp.Result.Ops) != 2 {
		t.Fatalf("unexpected dream response: %+v", dreamResp)
	}

	// Verify dream ACP runner was isolated (no DOROTHY_ADDR/DOROTHY_TOKEN) and closed.
	prompts := factory.allPrompts()
	var dreamPrompt *promptRecord
	for i := range prompts {
		if strings.Contains(prompts[i].Text, "后台“做梦”反思任务") {
			dreamPrompt = &prompts[i]
			break
		}
	}
	if dreamPrompt == nil {
		t.Fatalf("expected dream prompt to be recorded")
	}
	if dreamPrompt.DorothyAddr != "" || dreamPrompt.DorothyToken != "" || dreamPrompt.DorothyHome != "" || dreamPrompt.BinDir != "" {
		t.Fatalf("dream runner MUST NOT receive DOROTHY_* credentials: %+v", dreamPrompt)
	}
	if !strings.HasSuffix(filepath.Clean(dreamPrompt.CWD), "dream-workspace") {
		t.Fatalf("expected dream CWD in dream-workspace, got %q", dreamPrompt.CWD)
	}
	clients := factory.allClients()
	dreamClient := clients[len(clients)-1]
	if dreamClient.Alive() {
		t.Fatalf("expected dream ACP runner to be closed after TriggerDream")
	}

	// Verify c1 version history has v1 -> v2.
	resp, raw = ipcDo(t, info, http.MethodGet, "/v1/cognitions/c1/history", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/cognitions/c1/history status=%d body=%s", resp.StatusCode, string(raw))
	}
	var hist []model.CognitionVersion
	if err := json.Unmarshal(raw, &hist); err != nil {
		t.Fatalf("unmarshal cognition history: %v", err)
	}
	if len(hist) != 2 || hist[0].Version != 1 || hist[1].Version != 2 || hist[1].Source != "dream" {
		t.Fatalf("expected v1->v2 dream history, got %+v", hist)
	}

	// Verify NeedsRotation flagged for next turn.
	seg := eng.Snapshot().Segment
	if !seg.NeedsRotation || seg.RotationReason != "dream_updated" {
		t.Fatalf("expected NeedsRotation=true (dream_updated), got %+v", seg)
	}
}

func TestEngineIPCAuthAgreementsD41BrowserAndHistory(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false

	factory := newFakeACPFactory()
	fb := &fakeBrowser{}

	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           fb,
		SchedulerInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	info := eng.IPCInfo()

	// 1. Health check requires no auth.
	resp, _ := ipcDo(t, info, http.MethodGet, "/v1/health", nil, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/health expected 200, got %d", resp.StatusCode)
	}

	// 2. Protected endpoint rejects missing Bearer token with 401.
	resp, raw := ipcDo(t, info, http.MethodGet, "/v1/status", nil, false)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /v1/status without auth expected 401, got %d", resp.StatusCode)
	}
	var ipcErr model.IPCError
	_ = json.Unmarshal(raw, &ipcErr)
	if ipcErr.Code != "unauthorized" {
		t.Fatalf("expected unauthorized error code, got %+v", ipcErr)
	}

	// Produce one master message + one Dot reply.
	evCh, unsub := eng.Subscribe()
	defer unsub()
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "记住以后代码注释都用英文"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	masterMsg := waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerMaster
	}).Message
	dotMsg := waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot
	}).Message

	// 3. D41: Missing source_msg_id -> 400 invalid_source_msg.
	resp, raw = ipcDo(t, info, http.MethodPost, "/v1/agreements", model.AgreementAddRequest{
		Text: "伪造约定",
	}, true)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing source_msg_id, got %d (%s)", resp.StatusCode, string(raw))
	}
	_ = json.Unmarshal(raw, &ipcErr)
	if ipcErr.Code != "invalid_source_msg" {
		t.Fatalf("expected invalid_source_msg, got %+v", ipcErr)
	}

	// 4. D41: Non-master (Dot's own) source_msg_id -> 400 invalid_source_msg.
	resp, raw = ipcDo(t, info, http.MethodPost, "/v1/agreements", model.AgreementAddRequest{
		Text:        "伪造约定2",
		SourceMsgID: dotMsg.ID,
	}, true)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for dot source_msg_id, got %d (%s)", resp.StatusCode, string(raw))
	}
	_ = json.Unmarshal(raw, &ipcErr)
	if ipcErr.Code != "invalid_source_msg" {
		t.Fatalf("expected invalid_source_msg for dot message, got %+v", ipcErr)
	}

	// 5. D41: Valid master source_msg_id -> 201 and auto-fills SourceQuote.
	resp, raw = ipcDo(t, info, http.MethodPost, "/v1/agreements", model.AgreementAddRequest{
		Text:        "代码注释统一使用英文",
		SourceMsgID: masterMsg.ID,
	}, true)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for valid master msg, got %d (%s)", resp.StatusCode, string(raw))
	}
	var ag model.Agreement
	if err := json.Unmarshal(raw, &ag); err != nil {
		t.Fatalf("unmarshal agreement: %v", err)
	}
	if ag.SourceQuote != masterMsg.Text {
		t.Fatalf("expected auto-filled SourceQuote %q, got %q", masterMsg.Text, ag.SourceQuote)
	}

	// 6. History endpoints (recent, search, get by URL-encoded ID).
	resp, raw = ipcDo(t, info, http.MethodGet, "/v1/history/msg/"+url.PathEscape(masterMsg.ID), nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/history/msg/{id} status=%d body=%s", resp.StatusCode, string(raw))
	}
	var fetched model.HistoryMessage
	_ = json.Unmarshal(raw, &fetched)
	if fetched.ID != masterMsg.ID || fetched.Text != masterMsg.Text {
		t.Fatalf("unexpected fetched history msg: %+v", fetched)
	}

	resp, raw = ipcDo(t, info, http.MethodGet, "/v1/history/search?q="+url.QueryEscape("英文"), nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/history/search status=%d", resp.StatusCode)
	}
	var hits []model.HistorySearchHit
	_ = json.Unmarshal(raw, &hits)
	if len(hits) == 0 || hits[0].MsgID != masterMsg.ID {
		t.Fatalf("expected search hit for %q, got %+v", masterMsg.ID, hits)
	}

	// 7. Browser action forwarding.
	resp, raw = ipcDo(t, info, http.MethodPost, "/v1/browser/action", model.BrowserActionRequest{
		Action: "navigate",
		URL:    "https://dorothy.local",
	}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/browser/action status=%d body=%s", resp.StatusCode, string(raw))
	}
	var bResp model.BrowserActionResponse
	_ = json.Unmarshal(raw, &bResp)
	if !bResp.OK || !bResp.Wrapped || bResp.URL != "https://dorothy.local" {
		t.Fatalf("unexpected browser response: %+v", bResp)
	}
}

func TestEngineSwitchHarnessExternalMemoryEditAndIdleReap(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "claude-sonnet"
	cfg.Dream.Enabled = false
	cfg.IdleReapMinutes = 10

	var clock atomic.Int64
	baseTime := time.Date(2026, 12, 17, 10, 0, 0, 0, time.Local)
	clock.Store(baseTime.UnixNano())
	nowFn := func() time.Time {
		return time.Unix(0, clock.Load()).In(time.Local)
	}

	factory := newFakeACPFactory()
	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: 20 * time.Millisecond,
		Now:               nowFn,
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

	// Turn 1 on Claude.
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "第一条消息"}); err != nil {
		t.Fatalf("Send 1: %v", err)
	}
	waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot
	})
	session1 := eng.Snapshot().Segment.ACPSessionID

	// Advance clock past IdleReapMinutes (10m) -> idle reaper closes ACP client while preserving ACPSessionID.
	clock.Store(baseTime.Add(12 * time.Minute).UnixNano())
	deadline := time.Now().Add(2 * time.Second)
	for eng.Snapshot().Status.AgentConnected {
		if time.Now().After(deadline) {
			t.Fatalf("expected idle reaper to close ACP client")
		}
		time.Sleep(15 * time.Millisecond)
	}
	if eng.Snapshot().Segment.ACPSessionID != session1 {
		t.Fatalf("idle reaper must preserve ACPSessionID, got %q want %q", eng.Snapshot().Segment.ACPSessionID, session1)
	}

	// UI external memory edit sets NeedsRotation = true (D40).
	if err := eng.Send(model.Command{Kind: model.CmdAddCognition, Text: "UI 新增认知"}); err != nil {
		t.Fatalf("CmdAddCognition: %v", err)
	}
	if !eng.Snapshot().Segment.NeedsRotation {
		t.Fatalf("expected UI memory edit to set NeedsRotation=true")
	}

	// Switch harness to Codex -> config saved, NeedsRotation=true, next turn uses Codex.
	if err := eng.Send(model.Command{
		Kind: model.CmdSwitchHarness,
		Harness: &model.HarnessConfig{
			Kind:   model.HarnessCodex,
			Model:  "gpt-5.4",
			Effort: "medium",
		},
	}); err != nil {
		t.Fatalf("CmdSwitchHarness: %v", err)
	}
	waitForEvent(t, evCh, 2*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventConfigChanged && ev.Config != nil && ev.Config.Harness.Kind == model.HarnessCodex
	})

	// Verify config persisted to disk.
	loadedCfg, err := model.LoadConfig(filepath.Join(dataDir, "config.json"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if loadedCfg.Harness.Kind != model.HarnessCodex || loadedCfg.Harness.Model != "gpt-5.4" {
		t.Fatalf("expected persisted Codex config, got %+v", loadedCfg.Harness)
	}

	// Send turn 2 -> should start fresh ACP client with Codex harness & new ACPSessionID.
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "切到 Codex 后的第一句"}); err != nil {
		t.Fatalf("Send 2: %v", err)
	}
	waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot
	})

	prompts := factory.allPrompts()
	last := prompts[len(prompts)-1]
	if last.Harness != model.HarnessCodex {
		t.Fatalf("expected last prompt on Codex harness, got %q", last.Harness)
	}
	if last.SessionID == session1 {
		t.Fatalf("expected new session ID after harness switch, still got %q", last.SessionID)
	}
	if !strings.Contains(last.Text, "<dorothy-memory") || !strings.Contains(last.Text, "UI 新增认知") {
		t.Fatalf("expected rotated Codex wakeup prompt to include UI cognition:\n%s", last.Text)
	}
}

func TestReminderTimeAndCronParsing(t *testing.T) {
	now := time.Date(2026, 12, 17, 14, 30, 0, 0, time.Local)

	cases := []struct {
		in   string
		want time.Time
	}{
		{"+20s", now.Add(20 * time.Second)},
		{"20s", now.Add(20 * time.Second)},
		{"+5m", now.Add(5 * time.Minute)},
		{"1h30m", now.Add(90 * time.Minute)},
		{"in 15s", now.Add(15 * time.Second)},
		{"15:00", time.Date(2026, 12, 17, 15, 0, 0, 0, time.Local)},
		{"09:00", time.Date(2026, 12, 18, 9, 0, 0, 0, time.Local)},
		{"2026-12-18 08:15", time.Date(2026, 12, 18, 8, 15, 0, 0, time.Local)},
		{"2026-12-18 08:15:30", time.Date(2026, 12, 18, 8, 15, 30, 0, time.Local)},
	}
	for _, tc := range cases {
		got, err := parseReminderTime(tc.in, now)
		if err != nil {
			t.Errorf("parseReminderTime(%q) error: %v", tc.in, err)
			continue
		}
		if !got.Equal(tc.want) {
			t.Errorf("parseReminderTime(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}

	nextDaily, err := nextCronFire("daily 09:00", now)
	if err != nil {
		t.Fatalf("nextCronFire daily: %v", err)
	}
	wantDaily := time.Date(2026, 12, 18, 9, 0, 0, 0, time.Local)
	if !nextDaily.Equal(wantDaily) {
		t.Fatalf("nextCronFire(daily 09:00) = %v, want %v", nextDaily, wantDaily)
	}

	nextEvery, err := nextCronFire("every 30m", now)
	if err != nil {
		t.Fatalf("nextCronFire every: %v", err)
	}
	if !nextEvery.Equal(now.Add(30 * time.Minute)) {
		t.Fatalf("nextCronFire(every 30m) = %v, want %v", nextEvery, now.Add(30*time.Minute))
	}
}

func TestFormatToolSummaryUTF8Safe(t *testing.T) {
	// Reproduce multi-byte Chinese tool titles exceeding maxSummaryLength (160)
	// that previously sliced mid-rune with byte indexing.
	longChinese := strings.Repeat("检查阳台窗户有没有关", 20)
	tools := []string{
		`exec: dorothy reminder add --at "+15s" --text "检查阳台窗户有没有关"`,
		"任务工具：" + longChinese,
	}

	got := formatToolSummary(tools)
	if !utf8.ValidString(got) {
		t.Fatalf("formatToolSummary produced invalid UTF-8: %q", got)
	}
	if runeLen := utf8.RuneCountInString(got); runeLen > maxSummaryLength {
		t.Fatalf("expected rune length <= %d, got %d (%q)", maxSummaryLength, runeLen, got)
	}
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("expected truncated summary to end with '...', got %q", got)
	}

	// Short summary should remain untouched.
	short := formatToolSummary([]string{"检查窗户"})
	if short != "tools: 检查窗户" || !utf8.ValidString(short) {
		t.Fatalf("unexpected short summary: %q", short)
	}
}

func TestEngineProcessVisibilityToolsThoughtAndPlan(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false

	var clock atomic.Int64
	baseTime := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	clock.Store(baseTime.UnixNano())
	nowFn := func() time.Time { return time.Unix(0, clock.Load()).UTC() }

	factory := newFakeACPFactory()
	factory.onPrompt = func(c *fakeACPClient, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
		onEvent(model.TurnEvent{
			Type: model.TurnEventPlan,
			Plan: []model.PlanEntry{
				{Content: "Check status", Priority: "high", Status: "in_progress"},
				{Content: "Report back", Priority: "medium", Status: "pending"},
			},
		})
		onEvent(model.TurnEvent{Type: model.TurnEventThoughtDelta, Text: "先查一下"})
		clock.Store(baseTime.Add(3 * time.Second).UnixNano())
		onEvent(model.TurnEvent{Type: model.TurnEventThoughtDelta, Text: "再回答"})

		onEvent(model.TurnEvent{
			Type:       model.TurnEventToolStart,
			ToolCallID: "tc-1",
			ToolTitle:  "dorothy status",
			ToolKind:   "execute",
			ToolStatus: "in_progress",
			ToolInput:  `{"cmd":"dorothy status"}`,
		})
		clock.Store(baseTime.Add(5 * time.Second).UnixNano())
		onEvent(model.TurnEvent{
			Type:       model.TurnEventToolUpdate,
			ToolCallID: "tc-1",
			ToolStatus: "completed",
			ToolOutput: "status ok",
		})
		onEvent(model.TurnEvent{
			Type:       model.TurnEventToolStart,
			ToolCallID: "tc-2",
			ToolTitle:  "dorothy reminder list",
			ToolKind:   "read",
			ToolStatus: "in_progress",
			ToolInput:  `{"all":false}`,
		})
		clock.Store(baseTime.Add(6 * time.Second).UnixNano())
		onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "检查完毕，全部正常。"})
		return "end_turn", nil
	}

	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: 50 * time.Millisecond,
		Now:               nowFn,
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

	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "帮我检查状态"}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	var gotPlan []model.PlanEntry
	var dotMsg model.HistoryMessage
	deadline := time.After(5 * time.Second)
	for dotMsg.ID == "" {
		select {
		case ev := <-evCh:
			if ev.Kind == model.EventTurnPlan && ev.Turn != nil {
				gotPlan = ev.Turn.Plan
			}
			if ev.Kind == model.EventMessageAdded && ev.Message != nil {
				if ev.Message.Kind == model.MessageKindSegment {
					t.Fatalf("unexpected segment divider on very first turn of empty workspace: %+v", ev.Message)
				}
				if ev.Message.Speaker == model.SpeakerDot {
					dotMsg = *ev.Message
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for dot reply")
		}
	}

	if len(gotPlan) != 2 || gotPlan[0].Content != "Check status" || gotPlan[1].Status != "pending" {
		t.Fatalf("unexpected EventTurnPlan payload: %+v", gotPlan)
	}
	if dotMsg.Thought != "先查一下再回答" || dotMsg.ThoughtSeconds != 3 {
		t.Fatalf("unexpected thought metadata: thought=%q secs=%d", dotMsg.Thought, dotMsg.ThoughtSeconds)
	}
	if len(dotMsg.Tools) != 2 {
		t.Fatalf("expected 2 ordered tool steps, got %+v", dotMsg.Tools)
	}
	if dotMsg.Tools[0].ID != "tc-1" || dotMsg.Tools[0].Input != `{"cmd":"dorothy status"}` || dotMsg.Tools[0].Output != "status ok" || dotMsg.Tools[0].Status != "completed" {
		t.Fatalf("unexpected tool step 0: %+v", dotMsg.Tools[0])
	}
	if dotMsg.Tools[0].StartedAt.IsZero() || dotMsg.Tools[0].FinishedAt.IsZero() || dotMsg.Tools[0].FinishedAt.Before(dotMsg.Tools[0].StartedAt) {
		t.Fatalf("invalid tool step 0 timestamps: %+v", dotMsg.Tools[0])
	}
	if dotMsg.Tools[1].ID != "tc-2" || dotMsg.Tools[1].FinishedAt.IsZero() {
		t.Fatalf("expected tool step 1 finalized at turn end: %+v", dotMsg.Tools[1])
	}
	if !strings.Contains(dotMsg.ResultSummary, "dorothy status") || !strings.Contains(dotMsg.ResultSummary, "dorothy reminder list") {
		t.Fatalf("expected backwards-compatible ResultSummary, got %q", dotMsg.ResultSummary)
	}

	// Verify persisted snapshot contains identical rich metadata and no spurious segment card.
	snap := eng.Snapshot()
	if len(snap.Messages) != 2 {
		t.Fatalf("expected 2 messages (master + dot), got %d: %+v", len(snap.Messages), snap.Messages)
	}
	persistedDot := snap.Messages[1]
	if persistedDot.Thought != dotMsg.Thought || persistedDot.ThoughtSeconds != 3 || len(persistedDot.Tools) != 2 {
		t.Fatalf("persisted dot message lost rich metadata: %+v", persistedDot)
	}
}

func TestEngineStreamCardsErrorSegmentReminderAndConfigSync(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false

	var mode atomic.Int32 // 0=ok, 1=error, 2=cancel
	cancelStarted := make(chan struct{}, 1)
	cancelRelease := make(chan struct{})

	factory := newFakeACPFactory()
	factory.onPrompt = func(c *fakeACPClient, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
		if strings.Contains(text, "[INTERNAL_HANDOFF_REQUEST") {
			onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "## 当前目标与时间节点\n测试脉络"})
			return "end_turn", nil
		}
		switch mode.Load() {
		case 1:
			return "", errors.New("upstream gateway 503")
		case 2:
			select {
			case cancelStarted <- struct{}{}:
			default:
			}
			<-cancelRelease
			return "", context.Canceled
		default:
			onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "好的。"})
			return "end_turn", nil
		}
	}

	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: 15 * time.Millisecond,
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

	// 1. Initial turn establishes seg-001 with no segment divider.
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "第一句"}); err != nil {
		t.Fatalf("Send 1: %v", err)
	}
	waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot
	})

	// 2. Non-cancelled prompt error persists a MessageKindError card.
	mode.Store(1)
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "触发错误"}); err != nil {
		t.Fatalf("Send 2: %v", err)
	}
	errEv := waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Kind == model.MessageKindError
	})
	if errEv.Message.Speaker != model.SpeakerSystem || !strings.Contains(errEv.Message.Text, "upstream gateway 503") {
		t.Fatalf("unexpected error card message: %+v", errEv.Message)
	}

	// 3. Cancelled turn does NOT persist an error card.
	mode.Store(2)
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "取消这轮"}); err != nil {
		t.Fatalf("Send 3: %v", err)
	}
	<-cancelStarted
	_ = eng.Send(model.Command{Kind: model.CmdCancelTurn})
	close(cancelRelease)
	waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventTurnDone && ev.Turn != nil && ev.Turn.StopReason == "cancelled"
	})

	// 4. Updating Address and EnableDeepUI immediately re-syncs AGENTS.md.
	updatedCfg := eng.Snapshot().Config
	updatedCfg.Address = "老板"
	updatedCfg.EnableDeepUI = false
	if err := eng.Send(model.Command{Kind: model.CmdUpdateConfig, Config: &updatedCfg}); err != nil {
		t.Fatalf("CmdUpdateConfig: %v", err)
	}
	agentsRaw, err := os.ReadFile(filepath.Join(cfg.WorkspaceDir, "AGENTS.md"))
	if err != nil {
		t.Fatalf("read AGENTS.md: %v", err)
	}
	if !strings.Contains(string(agentsRaw), "称呼主人为“老板”") || strings.Contains(string(agentsRaw), "## Deep View 卡片界面") {
		t.Fatalf("AGENTS.md did not reflect config update:\n%s", string(agentsRaw))
	}

	// 5. Forced rotation followed by turn 4 emits MessageKindSegment and keeps wakeup clean.
	mode.Store(0)
	if _, err := eng.RotateNow(context.Background(), "manual_check", true); err != nil {
		t.Fatalf("RotateNow: %v", err)
	}
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "换段后第一句"}); err != nil {
		t.Fatalf("Send 4: %v", err)
	}
	segEv := waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Kind == model.MessageKindSegment
	})
	if segEv.Message.Speaker != model.SpeakerSystem || segEv.Message.RotationReason != "manual_check" || segEv.Message.SegmentID == "" {
		t.Fatalf("unexpected segment divider message: %+v", segEv.Message)
	}
	waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot
	})

	prompts := factory.allPrompts()
	lastPrompt := prompts[len(prompts)-1].Text
	if !strings.Contains(lastPrompt, "老板：") {
		t.Fatalf("expected wakeup prompt to reflect custom address 老板:\n%s", lastPrompt)
	}
	if strings.Contains(lastPrompt, "upstream gateway 503") || strings.Contains(lastPrompt, "已开启新对话段") {
		t.Fatalf("internal error/segment markers leaked into wakeup prompt:\n%s", lastPrompt)
	}

	// 6. Fired reminder appends a MessageKindReminder card to history and broadcasts it.
	info := eng.IPCInfo()
	resp, raw := ipcDo(t, info, http.MethodPost, "/v1/reminders", model.ReminderAddRequest{
		Text: "站起来喝口水",
		When: "+40ms",
	}, true)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/reminders status=%d body=%s", resp.StatusCode, string(raw))
	}
	remEv := waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Kind == model.MessageKindReminder
	})
	if remEv.Message.Speaker != model.SpeakerSystem || remEv.Message.Text != "站起来喝口水" || remEv.Message.ReminderID == "" {
		t.Fatalf("unexpected reminder card message: %+v", remEv.Message)
	}

	// Count error cards persisted: must be exactly 1 (non-cancelled error only).
	errCount := 0
	for _, m := range eng.Snapshot().Messages {
		if m.Kind == model.MessageKindError {
			errCount++
		}
	}
	if errCount != 1 {
		t.Fatalf("expected exactly 1 persisted error card, got %d", errCount)
	}
}
