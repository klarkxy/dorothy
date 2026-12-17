package ui

import (
	"bytes"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/model"
)

type fakeBridge struct {
	mu       sync.Mutex
	snap     model.StateSnapshot
	commands []model.Command
	subs     []chan model.Event
}

func newFakeBridge(snap model.StateSnapshot) *fakeBridge {
	return &fakeBridge{snap: snap}
}

func (f *fakeBridge) Send(cmd model.Command) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, cmd)
	return nil
}

func (f *fakeBridge) Subscribe() (<-chan model.Event, func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := make(chan model.Event, 32)
	f.subs = append(f.subs, ch)
	return ch, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for i, c := range f.subs {
			if c == ch {
				f.subs = append(f.subs[:i], f.subs[i+1:]...)
				close(ch)
				break
			}
		}
	}
}

func (f *fakeBridge) Snapshot() model.StateSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snap
}

func (f *fakeBridge) Commands() []model.Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]model.Command, len(f.commands))
	copy(out, f.commands)
	return out
}

func sampleSnapshot() model.StateSnapshot {
	base := time.Date(2026, 12, 17, 9, 30, 0, 0, time.Local)
	cfg := model.DefaultConfig("")
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "claude-sonnet-4-5"
	cfg.Harness.Effort = "low"
	cfg.Harness.MagpieURL = "https://magpie.local"

	return model.StateSnapshot{
		Status: model.RuntimeStatus{
			Busy:             false,
			AgentConnected:   true,
			BrowserConnected: true,
			Harness:          model.HarnessClaude,
			Model:            "claude-sonnet-4-5",
			SegmentID:        "seg-secret-99",
			ACPSessionID:     "acp-secret-42",
			TurnCount:        6,
			EstimatedTokens:  4200,
			IPCAddr:          "http://127.0.0.1:43210",
		},
		Config: cfg,
		Segment: model.SegmentState{
			SegmentID:    "seg-secret-99",
			ACPSessionID: "acp-secret-42",
			Harness:      model.HarnessClaude,
			Model:        "claude-sonnet-4-5",
		},
		Messages: []model.HistoryMessage{
			{
				ID:        "2026-12-17#001",
				Timestamp: base,
				Speaker:   model.SpeakerMaster,
				Text:      "以后汇报进展都先给一句话结论，再列最多三条要点。",
				SegmentID: "seg-secret-99",
			},
			{
				ID:        "2026-12-17#002",
				Timestamp: base.Add(6 * time.Second),
				Speaker:   model.SpeakerDot,
				Text:      "规矩已经记下，主人。以后汇报都会**先给结论**，再列最多三条要点。",
				SegmentID: "seg-secret-99",
			},
		},
		Agreements: []model.Agreement{
			{
				ID:          "a1",
				Text:        "汇报进展先给一句话结论，再列最多三条要点",
				SourceMsgID: "2026-12-17#001",
				SourceQuote: "以后汇报进展都先给一句话结论，再列最多三条要点。",
				CreatedAt:   base.Add(5 * time.Second),
				UpdatedAt:   base.Add(5 * time.Second),
				Active:      true,
			},
		},
		Cognitions: []model.Cognition{
			{
				ID:          "c1",
				Text:        "主人偏好早间安静高效同步，午后处理深度工程任务",
				Version:     2,
				Pinned:      false,
				Active:      true,
				CreatedAt:   base.Add(-24 * time.Hour),
				ConfirmedAt: base,
				UpdatedAt:   base,
				History: []model.CognitionVersion{
					{
						Version:   1,
						Text:      "主人喜欢早上简洁汇报",
						Reason:    "初次对话观察",
						UpdatedAt: base.Add(-24 * time.Hour),
						Source:    "dot",
					},
					{
						Version:   2,
						Text:      "主人偏好早间安静高效同步，午后处理深度工程任务",
						Reason:    "夜间做梦合并近期作息线索",
						UpdatedAt: base,
						Source:    "dream",
					},
				},
			},
		},
		Reminders: []model.Reminder{
			{
				ID:        "r1",
				Text:      "检查 PR 回归测试结果",
				FireAt:    base.Add(2 * time.Hour),
				Status:    model.ReminderActive,
				CreatedAt: base,
				UpdatedAt: base,
			},
			{
				ID:        "r2",
				Text:      "整理周报草稿",
				FireAt:    base.Add(5 * time.Hour),
				Status:    model.ReminderPaused,
				CreatedAt: base,
				UpdatedAt: base,
			},
		},
		Dream: model.DreamState{
			LastDreamAt:           base.Add(-1 * time.Hour),
			CognitionStoreVersion: 3,
		},
	}
}

func TestChatViewSendAndStreaming(t *testing.T) {
	bridge := newFakeBridge(sampleSnapshot())
	st := NewState(bridge)
	tt := ui.NewTester(st.Render, 1120, 760)
	defer tt.Frame()

	// Chinese conversation renders without exposing internal SegmentID / ACPSessionID (D8).
	if !tt.HasText("以后汇报进展都先给一句话结论") {
		t.Fatalf("expected master Chinese message in chat view; texts=%v", tt.Texts())
	}
	if !tt.HasText("规矩已经记下") {
		t.Fatalf("expected Dot Chinese reply in chat view; texts=%v", tt.Texts())
	}
	if tt.HasText("seg-secret-99") || tt.HasText("acp-secret-42") {
		t.Fatalf("D8 violation: Chat view must never expose SegmentID or ACPSessionID; texts=%v", tt.Texts())
	}

	// Verify IME preedit does not prematurely submit or mutate chatInput.
	tt.Compose("nihao", 5)
	if st.chatInput != "" {
		t.Fatalf("expected uncommitted IME composition not to mutate chatInput, got %q", st.chatInput)
	}
	tt.Compose("", 0)

	// Type Chinese text, verify Shift+Enter inserts a newline instead of sending.
	tt.Type("第一行内容")
	tt.Key(ui.Shift, ui.KeyEnter)
	tt.Type("第二行内容")
	if len(bridge.Commands()) != 0 {
		t.Fatalf("Shift+Enter should insert newline, not send command; got %+v", bridge.Commands())
	}
	if !strings.Contains(st.chatInput, "\n") {
		t.Fatalf("expected newline after Shift+Enter, got %q", st.chatInput)
	}

	// Plain Enter dispatches CmdSendMessage and clears composer.
	tt.Key(0, ui.KeyEnter)
	tt.Frame()

	cmds := bridge.Commands()
	if len(cmds) != 1 || cmds[0].Kind != model.CmdSendMessage {
		t.Fatalf("expected 1 CmdSendMessage, got %+v", cmds)
	}
	if cmds[0].Text != "第一行内容\n第二行内容" {
		t.Fatalf("unexpected CmdSendMessage text: %q", cmds[0].Text)
	}
	if st.chatInput != "" {
		t.Fatalf("expected chatInput cleared after Enter send, got %q", st.chatInput)
	}

	// Streaming tool + text delta update renders smoothly.
	st.ApplyEvent(model.Event{
		Kind: model.EventStatusChanged,
		Status: &model.RuntimeStatus{
			Busy:    true,
			Harness: model.HarnessClaude,
		},
	})
	st.ApplyEvent(model.Event{
		Kind: model.EventTurnTool,
		Turn: &model.TurnEvent{
			Type:      model.TurnEventToolStart,
			ToolTitle: "查询明日提醒",
		},
	})
	st.ApplyEvent(model.Event{
		Kind: model.EventTurnDelta,
		Turn: &model.TurnEvent{
			Type: model.TurnEventTextDelta,
			Text: "正在为您核对",
		},
	})
	st.ApplyEvent(model.Event{
		Kind: model.EventTurnDelta,
		Turn: &model.TurnEvent{
			Type: model.TurnEventTextDelta,
			Text: "明天的日程安排。",
		},
	})
	tt.Frame()
	tt.Advance(500 * time.Millisecond)

	if !tt.HasText("正在执行：查询明日提醒") {
		t.Fatalf("expected active tool indicator in streaming bubble; texts=%v", tt.Texts())
	}
	if !tt.HasText("正在为您核对明天的日程安排。") {
		t.Fatalf("expected streamed reply text in chat view; texts=%v", tt.Texts())
	}

	// Turn done + final message clears streaming buffer cleanly.
	st.ApplyEvent(model.Event{Kind: model.EventTurnDone})
	st.ApplyEvent(model.Event{
		Kind: model.EventMessageAdded,
		Message: &model.HistoryMessage{
			ID:      "2026-12-17#003",
			Speaker: model.SpeakerDot,
			Text:    "明天的日程已经核对完毕。",
		},
	})
	tt.Frame()

	if st.StreamingText != "" || st.ActiveToolTitle != "" {
		t.Fatalf("expected streaming state cleared after turn done, got text=%q tool=%q", st.StreamingText, st.ActiveToolTitle)
	}
	if !tt.HasText("明天的日程已经核对完毕。") {
		t.Fatalf("expected finalized Dot message in chat view; texts=%v", tt.Texts())
	}
}

func TestMemoryViewAgreementsCognitionsAndDream(t *testing.T) {
	bridge := newFakeBridge(sampleSnapshot())
	st := NewState(bridge)
	tt := ui.NewTester(st.Render, 1120, 760)
	defer tt.Frame()

	if err := tt.Click("记忆"); err != nil {
		t.Fatalf("click 记忆 tab: %v", err)
	}
	if st.SelectedTab() != TabMemory {
		t.Fatalf("expected TabMemory, got %q", st.SelectedTab())
	}

	if !tt.HasText("出处: 2026-12-17#001") {
		t.Fatalf("expected agreement source message badge; texts=%v", tt.Texts())
	}
	if !tt.HasText("以后汇报进展都先给一句话结论，再列最多三条要点。") {
		t.Fatalf("expected agreement source quote; texts=%v", tt.Texts())
	}
	if !tt.HasText("v2") {
		t.Fatalf("expected cognition version badge v2; texts=%v", tt.Texts())
	}

	// Expand cognition version history (AC-4).
	if err := tt.Click("展开版本历史"); err != nil {
		t.Fatalf("click 展开版本历史: %v", err)
	}
	if !tt.HasText("v1") || !tt.HasText("主人喜欢早上简洁汇报") || !tt.HasText("夜间做梦合并近期作息线索") {
		t.Fatalf("expected full v1 -> v2 cognition history when expanded; texts=%v", tt.Texts())
	}

	// Trigger dream pass.
	if err := tt.Click("立即做梦"); err != nil {
		t.Fatalf("click 立即做梦: %v", err)
	}

	// Pin cognition.
	if err := tt.Click("置顶"); err != nil {
		t.Fatalf("click 置顶: %v", err)
	}

	cmds := bridge.Commands()
	var sawDream, sawPin bool
	for _, cmd := range cmds {
		if cmd.Kind == model.CmdTriggerDream {
			sawDream = true
		}
		if cmd.Kind == model.CmdPinCognition && cmd.TargetID == "c1" && cmd.Pinned != nil && *cmd.Pinned {
			sawPin = true
		}
	}
	if !sawDream {
		t.Fatalf("expected CmdTriggerDream command, got %+v", cmds)
	}
	if !sawPin {
		t.Fatalf("expected CmdPinCognition(c1, true) command, got %+v", cmds)
	}
}

func TestRemindersViewStatusAndActions(t *testing.T) {
	bridge := newFakeBridge(sampleSnapshot())
	st := NewState(bridge)
	tt := ui.NewTester(st.Render, 1120, 760)
	defer tt.Frame()

	if err := tt.Click("提醒"); err != nil {
		t.Fatalf("click 提醒 tab: %v", err)
	}
	if st.SelectedTab() != TabReminders {
		t.Fatalf("expected TabReminders, got %q", st.SelectedTab())
	}

	if !tt.HasText("进行中") || !tt.HasText("已暂停") {
		t.Fatalf("expected natural Chinese reminder statuses; texts=%v", tt.Texts())
	}
	if !tt.HasText("检查 PR 回归测试结果") {
		t.Fatalf("expected reminder text; texts=%v", tt.Texts())
	}

	if err := tt.Click("暂停"); err != nil {
		t.Fatalf("click 暂停: %v", err)
	}
	if err := tt.Click("恢复"); err != nil {
		t.Fatalf("click 恢复: %v", err)
	}
	if err := tt.Click("删除"); err != nil {
		t.Fatalf("click 删除: %v", err)
	}

	cmds := bridge.Commands()
	if len(cmds) != 3 {
		t.Fatalf("expected 3 reminder commands, got %+v", cmds)
	}
	if cmds[0].Kind != model.CmdPauseReminder || cmds[0].TargetID != "r1" {
		t.Fatalf("unexpected first command: %+v", cmds[0])
	}
	if cmds[1].Kind != model.CmdResumeReminder || cmds[1].TargetID != "r2" {
		t.Fatalf("unexpected second command: %+v", cmds[1])
	}
	if cmds[2].Kind != model.CmdDeleteReminder || cmds[2].TargetID != "r1" {
		t.Fatalf("unexpected third command: %+v", cmds[2])
	}

	// Quick-add a reminder via the form inputs and clicking 添加.
	st.mu.Lock()
	st.reminderWhenInput = "+30s"
	st.reminderTextInput = "给主人泡茶"
	st.mu.Unlock()
	tt.Frame()
	if err := tt.Click("添加"); err != nil {
		t.Fatalf("click 添加: %v", err)
	}
	cmds = bridge.Commands()
	if len(cmds) != 4 || cmds[3].Kind != model.CmdAddReminder || cmds[3].Text != "给主人泡茶" || cmds[3].FireAt == nil {
		t.Fatalf("expected CmdAddReminder with parsed FireAt, got %+v", cmds)
	}
}

func TestBannersAndDismissal(t *testing.T) {
	bridge := newFakeBridge(sampleSnapshot())
	st := NewState(bridge)
	tt := ui.NewTester(st.Render, 1120, 760)
	defer tt.Frame()

	st.ApplyEvent(model.Event{
		Kind:  model.EventError,
		Error: "连接 ACP 引擎超时",
	})
	st.ApplyEvent(model.Event{
		Kind: model.EventReminderNotification,
		Reminder: &model.Reminder{
			ID:     "r9",
			Text:   "下午三点开会",
			Status: model.ReminderFired,
		},
	})
	tt.Frame()

	if !tt.HasText("连接 ACP 引擎超时") || !tt.HasText("到点提醒：下午三点开会") {
		t.Fatalf("expected error and reminder banners; texts=%v", tt.Texts())
	}

	if err := tt.Click("关闭"); err != nil {
		t.Fatalf("click 关闭 on error banner: %v", err)
	}
	if err := tt.Click("知道了"); err != nil {
		t.Fatalf("click 知道了 on reminder banner: %v", err)
	}
	if tt.HasText("连接 ACP 引擎超时") || tt.HasText("到点提醒：下午三点开会") {
		t.Fatalf("expected banners dismissed; texts=%v", tt.Texts())
	}
}

func TestSettingsViewSwitchHarnessAndDiagnostics(t *testing.T) {
	bridge := newFakeBridge(sampleSnapshot())
	st := NewState(bridge)
	tt := ui.NewTester(st.Render, 1120, 760)
	defer tt.Frame()

	if err := tt.Click("设置"); err != nil {
		t.Fatalf("click 设置 tab: %v", err)
	}
	if st.SelectedTab() != TabSettings {
		t.Fatalf("expected TabSettings, got %q", st.SelectedTab())
	}

	// Diagnostics appear in Settings (not Chat).
	if !tt.HasText("seg-secret-99") || !tt.HasText("acp-secret-42") || !tt.HasText("http://127.0.0.1:43210") {
		t.Fatalf("expected runtime diagnostics in Settings view; texts=%v", tt.Texts())
	}

	// Switch harness to codex and save.
	if err := tt.Click("codex"); err != nil {
		t.Fatalf("click codex harness segment: %v", err)
	}
	if err := tt.Click("保存并切换 Agent"); err != nil {
		t.Fatalf("click 保存并切换 Agent: %v", err)
	}

	// Also test manual segment rotation button.
	if err := tt.Click("手动换段"); err != nil {
		t.Fatalf("click 手动换段: %v", err)
	}

	cmds := bridge.Commands()
	if len(cmds) != 2 {
		t.Fatalf("expected 2 commands (CmdSwitchHarness + CmdRotateSegment), got %+v", cmds)
	}
	if cmds[0].Kind != model.CmdSwitchHarness || cmds[0].Harness == nil || cmds[0].Harness.Kind != model.HarnessCodex {
		t.Fatalf("expected CmdSwitchHarness with codex, got %+v", cmds[0])
	}
	if cmds[1].Kind != model.CmdRotateSegment {
		t.Fatalf("expected CmdRotateSegment, got %+v", cmds[1])
	}
}

func TestRenderViewPNGAndTrayIcon(t *testing.T) {
	snap := sampleSnapshot()
	tmpDir := t.TempDir()

	for _, tab := range []Tab{TabChat, TabMemory, TabReminders, TabSettings} {
		outPath := filepath.Join(tmpDir, string(tab)+".png")
		if err := RenderViewPNG(snap, tab, 1120, 760, outPath); err != nil {
			t.Fatalf("RenderViewPNG(%s): %v", tab, err)
		}
		raw, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("read PNG %s: %v", outPath, err)
		}
		if len(raw) == 0 {
			t.Fatalf("empty PNG for tab %s", tab)
		}
		cfg, err := png.DecodeConfig(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("decode PNG %s: %v", outPath, err)
		}
		if cfg.Width != 1120 || cfg.Height != 760 {
			t.Fatalf("unexpected PNG dimensions for %s: %dx%d", tab, cfg.Width, cfg.Height)
		}
	}

	iconBytes := generateTrayIconPNG()
	iconCfg, err := png.DecodeConfig(bytes.NewReader(iconBytes))
	if err != nil {
		t.Fatalf("decode tray icon PNG: %v", err)
	}
	if iconCfg.Width != 32 || iconCfg.Height != 32 {
		t.Fatalf("expected 32x32 tray icon, got %dx%d", iconCfg.Width, iconCfg.Height)
	}
}

func TestParseReminderSchedule(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.Local)

	fireAt, cronExpr, err := parseReminderSchedule("+30s", now)
	if err != nil || cronExpr != "" || fireAt == nil || !fireAt.Equal(now.Add(30*time.Second)) {
		t.Fatalf("unexpected +30s parse: fireAt=%v cron=%q err=%v", fireAt, cronExpr, err)
	}

	fireAt, cronExpr, err = parseReminderSchedule("2026-12-17 18:00", now)
	if err != nil || cronExpr != "" || fireAt == nil || fireAt.Hour() != 18 || fireAt.Minute() != 0 {
		t.Fatalf("unexpected absolute parse: fireAt=%v cron=%q err=%v", fireAt, cronExpr, err)
	}

	fireAt, cronExpr, err = parseReminderSchedule("0 9 * * *", now)
	if err != nil || fireAt != nil || cronExpr != "0 9 * * *" {
		t.Fatalf("unexpected cron parse: fireAt=%v cron=%q err=%v", fireAt, cronExpr, err)
	}

	if _, _, err := parseReminderSchedule("not-a-time", now); err == nil {
		t.Fatalf("expected error for invalid schedule")
	}
}
