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
	cfg.Theme = "light"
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
		Agents: []model.DiscoveredAgent{
			{
				ID:        "claude",
				Name:      "Claude Code",
				Command:   "claude-agent-acp",
				Installed: true,
				Probed:    true,
				Models: []model.ModelOption{
					{ID: "default", Name: "CLI 默认"},
					{ID: "claude-sonnet-4-5", Name: "Claude Sonnet 4.5", Efforts: []string{"high", "low", "medium"}},
					{ID: "claude-opus-4-6", Name: "Claude Opus 4.6", Efforts: []string{"low", "medium", "high", "max"}},
				},
				Efforts:       []string{"low", "medium", "high"},
				CurrentModel:  "claude-sonnet-4-5",
				CurrentEffort: "low",
			},
			{
				ID:        "opencode",
				Name:      "OpenCode",
				Command:   "opencode",
				Args:      []string{"acp"},
				Installed: true,
				Probed:    false,
			},
			{
				ID:        "my-local",
				Name:      "My Local ACP",
				Command:   "my-local-acp",
				Installed: true,
				Custom:    true,
			},
			{
				ID:        "gemini",
				Name:      "Gemini CLI",
				Command:   "gemini",
				Args:      []string{"--acp"},
				Installed: false,
			},
		},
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
				Text:      "规矩已经记下，以后汇报都会**先给结论**，再列最多三条要点。",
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
				Text:        "偏好早间安静高效同步，午后处理深度工程任务",
				Version:     2,
				Pinned:      false,
				Active:      true,
				CreatedAt:   base.Add(-24 * time.Hour),
				ConfirmedAt: base,
				UpdatedAt:   base,
				History: []model.CognitionVersion{
					{
						Version:   1,
						Text:      "喜欢早上简洁汇报",
						Reason:    "初次对话观察",
						UpdatedAt: base.Add(-24 * time.Hour),
						Source:    "dot",
					},
					{
						Version:   2,
						Text:      "偏好早间安静高效同步，午后处理深度工程任务",
						Reason:    "夜间整理合并近期作息线索",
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

func TestChatViewCleanVerticalAndStreaming(t *testing.T) {
	bridge := newFakeBridge(sampleSnapshot())
	st := NewState(bridge)
	st.nowFn = func() time.Time { return time.Date(2026, 12, 17, 11, 0, 0, 0, time.Local) }
	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
	defer tt.Frame()

	// Conversation renders cleanly with date divider and zero chrome clutter.
	if !tt.HasText("以后汇报进展都先给一句话结论") {
		t.Fatalf("expected master Chinese message in chat view; texts=%v", tt.Texts())
	}
	if !tt.HasText("规矩已经记下") {
		t.Fatalf("expected Dot Chinese reply in chat view; texts=%v", tt.Texts())
	}
	if !tt.HasText("今天") {
		t.Fatalf("expected quiet date divider 今天; texts=%v", tt.Texts())
	}
	for _, forbidden := range []string{"seg-secret-99", "acp-secret-42", "在线候命", "桌面管家", "常驻托盘守护中", "主人"} {
		if tt.HasText(forbidden) {
			t.Fatalf("chat view must hide noisy/internal label %q; texts=%v", forbidden, tt.Texts())
		}
	}

	// Verify IME preedit does not prematurely submit or mutate chatInput.
	tt.Compose("nihao", 5)
	if st.chatInput != "" {
		t.Fatalf("expected uncommitted IME composition not to mutate chatInput, got %q", st.chatInput)
	}
	tt.Compose("", 0)

	// Shift+Enter inserts a newline instead of sending.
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

	// Streaming tool + text delta update renders humanized status (never raw tool IDs).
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
			ToolTitle: "doro_reminder_list",
		},
	})
	st.ApplyEvent(model.Event{
		Kind: model.EventTurnDelta,
		Turn: &model.TurnEvent{
			Type: model.TurnEventTextDelta,
			Text: "正在核对",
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

	if !tt.HasText("正在核对提醒…") {
		t.Fatalf("expected humanized tool activity line; texts=%v", tt.Texts())
	}
	if tt.HasText("doro_reminder_list") {
		t.Fatalf("must not expose raw tool ID in chat stream; texts=%v", tt.Texts())
	}
	if !tt.HasText("正在核对明天的日程安排。") {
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

func TestEmptyStateQuickAgentSwitch(t *testing.T) {
	snap := sampleSnapshot()
	snap.Messages = nil
	snap.Config.Harness.Kind = model.HarnessGemini // not installed
	bridge := newFakeBridge(snap)
	st := NewState(bridge)
	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
	defer tt.Frame()

	if !tt.HasText("有什么需要我办的？") {
		t.Fatalf("expected calm empty state greeting; texts=%v", tt.Texts())
	}
	if err := tt.Click("明天 9 点提醒我开周会"); err != nil {
		t.Fatalf("click empty state suggestion: %v", err)
	}
	if st.chatInput != "明天 9 点提醒我开周会" {
		t.Fatalf("expected suggestion to fill composer draft, got %q", st.chatInput)
	}
	if err := tt.Click("OpenCode"); err != nil {
		t.Fatalf("click detected installed OpenCode pill in empty state: %v", err)
	}
	cmds := bridge.Commands()
	if len(cmds) != 1 || cmds[0].Kind != model.CmdSwitchHarness || cmds[0].Harness == nil || cmds[0].Harness.Kind != model.HarnessOpenCode {
		t.Fatalf("expected CmdSwitchHarness(opencode), got %+v", cmds)
	}
}

func TestAgentPickerLazyProbeSwitchAndCustomAgent(t *testing.T) {
	bridge := newFakeBridge(sampleSnapshot())
	st := NewState(bridge)
	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
	defer tt.Frame()

	// Open Agent & Model picker from the bottom composer chip.
	if err := tt.Click("Claude"); err != nil {
		t.Fatalf("click composer agent chip: %v", err)
	}
	if st.ActiveOverlay() != OverlayAgentPicker {
		t.Fatalf("expected OverlayAgentPicker, got %q", st.ActiveOverlay())
	}

	// Uninstalled agents are collapsed by default.
	if tt.HasText("Gemini CLI") {
		t.Fatalf("expected uninstalled Gemini CLI collapsed initially; texts=%v", tt.Texts())
	}
	if err := tt.Click("未安装 1 个"); err != nil {
		t.Fatalf("expand uninstalled section: %v", err)
	}
	if !tt.HasText("Gemini CLI") {
		t.Fatalf("expected Gemini CLI after expanding uninstalled section; texts=%v", tt.Texts())
	}

	// Clicking unprobed installed agent OpenCode lazily fires CmdProbeAgent.
	if err := tt.Click("OpenCode"); err != nil {
		t.Fatalf("click OpenCode agent row: %v", err)
	}
	cmds := bridge.Commands()
	if len(cmds) != 1 || cmds[0].Kind != model.CmdProbeAgent || cmds[0].TargetID != "opencode" {
		t.Fatalf("expected lazy CmdProbeAgent(opencode), got %+v", cmds)
	}

	// Simulate EventAgentsUpdated arriving with probed OpenCode models + efforts.
	updatedAgents := append([]model.DiscoveredAgent(nil), sampleSnapshot().Agents...)
	updatedAgents[1].Probed = true
	updatedAgents[1].Probing = false
	updatedAgents[1].Models = []model.ModelOption{
		{ID: "ds-flash", Name: "DS Flash", Efforts: []string{"high", "low", "medium"}},
	}
	st.ApplyEvent(model.Event{
		Kind:   model.EventAgentsUpdated,
		Agents: updatedAgents,
	})
	tt.Frame()

	if !tt.HasText("DS Flash") {
		t.Fatalf("expected dynamically probed DS Flash model; texts=%v", tt.Texts())
	}

	// Clicking a model dispatches CmdSwitchHarness and closes the popover.
	if err := tt.Click("DS Flash"); err != nil {
		t.Fatalf("click DS Flash model: %v", err)
	}
	if st.ActiveOverlay() != OverlayNone {
		t.Fatalf("expected overlay closed after model selection, got %q", st.ActiveOverlay())
	}
	cmds = bridge.Commands()
	if len(cmds) != 2 || cmds[1].Kind != model.CmdSwitchHarness || cmds[1].Harness == nil || cmds[1].Harness.Kind != model.HarnessOpenCode || cmds[1].Harness.Model != "ds-flash" {
		t.Fatalf("expected CmdSwitchHarness(opencode, ds-flash), got %+v", cmds)
	}

	// Re-open picker and test adding + removing a custom ACP agent.
	st.SetOverlay(OverlayAgentPicker)
	tt.Frame()
	if err := tt.Click("移除"); err != nil {
		t.Fatalf("click 移除 on custom agent: %v", err)
	}
	if err := tt.Click("自定义"); err != nil {
		t.Fatalf("click 自定义: %v", err)
	}
	st.mu.Lock()
	st.customNameInput = "Local Bot"
	st.customCmdInput = "local-bot"
	st.customArgsInput = "acp --stdio"
	st.mu.Unlock()
	tt.Frame()
	if err := tt.Click("添加"); err != nil {
		t.Fatalf("click 添加 custom agent: %v", err)
	}

	cmds = bridge.Commands()
	if len(cmds) != 4 {
		t.Fatalf("expected 4 total commands, got %+v", cmds)
	}
	if cmds[2].Kind != model.CmdRemoveCustomAgent || cmds[2].TargetID != "my-local" {
		t.Fatalf("expected CmdRemoveCustomAgent(my-local), got %+v", cmds[2])
	}
	if cmds[3].Kind != model.CmdAddCustomAgent || cmds[3].CustomAgent == nil || cmds[3].CustomAgent.Command != "local-bot" {
		t.Fatalf("expected CmdAddCustomAgent(local-bot), got %+v", cmds[3])
	}
}

func TestMemoryOverlayAgreementsCognitionsAndDream(t *testing.T) {
	bridge := newFakeBridge(sampleSnapshot())
	st := NewState(bridge)
	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
	defer tt.Frame()

	if err := tt.Click("记忆"); err != nil {
		t.Fatalf("click 记忆 trigger: %v", err)
	}
	if st.ActiveOverlay() != OverlayMemory {
		t.Fatalf("expected OverlayMemory, got %q", st.ActiveOverlay())
	}

	// Agreements sub-tab shows clean human-readable quote without noisy ID badge.
	if !tt.HasText("原话：“以后汇报进展都先给一句话结论，再列最多三条要点。”") {
		t.Fatalf("expected agreement human quote; texts=%v", tt.Texts())
	}
	if tt.HasText("出处: 2026-12-17#001") {
		t.Fatalf("expected ugly SourceMsgID badge hidden; texts=%v", tt.Texts())
	}

	// Switch to 认知 sub-tab.
	if err := tt.Click("认知"); err != nil {
		t.Fatalf("click 认知 sub-tab: %v", err)
	}
	if !tt.HasText("v2") {
		t.Fatalf("expected cognition version pill v2; texts=%v", tt.Texts())
	}

	// Expand cognition version history (v1 -> v2).
	if err := tt.Click("历史"); err != nil {
		t.Fatalf("click 历史: %v", err)
	}
	if !tt.HasText("v1") || !tt.HasText("喜欢早上简洁汇报") || !tt.HasText("夜间整理合并近期作息线索") {
		t.Fatalf("expected full v1 -> v2 cognition history when expanded; texts=%v", tt.Texts())
	}

	// Trigger dream pass & pin cognition.
	if err := tt.Click("整理"); err != nil {
		t.Fatalf("click 整理: %v", err)
	}
	if err := tt.Click("置顶"); err != nil {
		t.Fatalf("click 置顶: %v", err)
	}

	// Back button returns from pushed page to chat.
	if err := tt.Click("返回对话"); err != nil {
		t.Fatalf("click 返回对话: %v", err)
	}
	if st.ActiveOverlay() != OverlayNone {
		t.Fatalf("expected OverlayNone after back, got %q", st.ActiveOverlay())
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

func TestRemindersOverlayStatusAndQuickAdd(t *testing.T) {
	bridge := newFakeBridge(sampleSnapshot())
	st := NewState(bridge)
	st.nowFn = func() time.Time { return time.Date(2026, 12, 17, 10, 0, 0, 0, time.Local) }
	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
	defer tt.Frame()

	if err := tt.Click("提醒"); err != nil {
		t.Fatalf("click 提醒 trigger: %v", err)
	}
	if st.ActiveOverlay() != OverlayReminders {
		t.Fatalf("expected OverlayReminders, got %q", st.ActiveOverlay())
	}

	if !tt.HasText("待提醒") || !tt.HasText("1 小时后") || !tt.HasText("已暂停") {
		t.Fatalf("expected grouped reminder list and statuses; texts=%v", tt.Texts())
	}
	if !tt.HasText("11:30") || !tt.HasText("检查 PR 回归测试结果") {
		t.Fatalf("expected tabular time and reminder text; texts=%v", tt.Texts())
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

	// Quick-add via preset + content.
	if err := tt.Click("明天 09:00"); err != nil {
		t.Fatalf("click 明天 09:00 preset: %v", err)
	}
	st.mu.Lock()
	st.reminderTextInput = "同步发布清单"
	st.mu.Unlock()
	tt.Frame()
	if err := tt.Click("添加"); err != nil {
		t.Fatalf("click 添加: %v", err)
	}

	cmds := bridge.Commands()
	if len(cmds) != 4 {
		t.Fatalf("expected 4 reminder commands, got %+v", cmds)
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
	if cmds[3].Kind != model.CmdAddReminder || cmds[3].Text != "同步发布清单" || cmds[3].FireAt == nil || cmds[3].FireAt.Hour() != 9 {
		t.Fatalf("expected CmdAddReminder for tomorrow 09:00, got %+v", cmds[3])
	}
}

func TestBannersAndDismissal(t *testing.T) {
	bridge := newFakeBridge(sampleSnapshot())
	st := NewState(bridge)
	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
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

	if !tt.HasText("连接 ACP 引擎超时") || !tt.HasText("下午三点开会") || !tt.HasText("提醒 · ") {
		t.Fatalf("expected error and reminder banners; texts=%v", tt.Texts())
	}

	if err := tt.Click("关闭"); err != nil {
		t.Fatalf("click 关闭 on error banner: %v", err)
	}
	if err := tt.Click("知道了"); err != nil {
		t.Fatalf("click 知道了 on reminder banner: %v", err)
	}
	if tt.HasText("连接 ACP 引擎超时") || tt.HasText("下午三点开会") {
		t.Fatalf("expected banners dismissed; texts=%v", tt.Texts())
	}
}

func TestSettingsOverlayThemeAndCollapsedAdvanced(t *testing.T) {
	bridge := newFakeBridge(sampleSnapshot())
	st := NewState(bridge)
	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
	defer tt.Frame()

	if err := tt.Click("设置"); err != nil {
		t.Fatalf("click 设置 trigger: %v", err)
	}
	if st.ActiveOverlay() != OverlaySettings {
		t.Fatalf("expected OverlaySettings, got %q", st.ActiveOverlay())
	}

	// Diagnostics MUST be hidden by default inside the collapsed 高级 disclosure.
	if tt.HasText("seg-secret-99") || tt.HasText("acp-secret-42") || tt.HasText("http://127.0.0.1:43210") {
		t.Fatalf("expected technical diagnostics collapsed by default in Settings; texts=%v", tt.Texts())
	}

	// Switching theme dispatches CmdUpdateConfig immediately.
	if err := tt.Click("深色"); err != nil {
		t.Fatalf("click 深色 theme segment: %v", err)
	}

	// Expanding 高级 reveals diagnostics and 手动换段.
	if err := tt.Click("高级"); err != nil {
		t.Fatalf("click 高级 disclosure: %v", err)
	}
	if !tt.HasText("seg-secret-99") || !tt.HasText("acp-secret-42") || !tt.HasText("http://127.0.0.1:43210") {
		t.Fatalf("expected runtime diagnostics after expanding 高级; texts=%v", tt.Texts())
	}
	if err := tt.Click("手动换段"); err != nil {
		t.Fatalf("click 手动换段: %v", err)
	}

	cmds := bridge.Commands()
	if len(cmds) != 2 {
		t.Fatalf("expected 2 commands (CmdUpdateConfig + CmdRotateSegment), got %+v", cmds)
	}
	if cmds[0].Kind != model.CmdUpdateConfig || cmds[0].Config == nil || cmds[0].Config.Theme != "dark" {
		t.Fatalf("expected CmdUpdateConfig with theme=dark, got %+v", cmds[0])
	}
	if cmds[1].Kind != model.CmdRotateSegment {
		t.Fatalf("expected CmdRotateSegment, got %+v", cmds[1])
	}
}

func TestRenderViewPNGAndTrayIcon(t *testing.T) {
	snap := sampleSnapshot()
	tmpDir := t.TempDir()

	for _, view := range []OverlayKind{TabChat, TabMemory, TabReminders, TabSettings, TabAgents} {
		outPath := filepath.Join(tmpDir, string(view)+".png")
		if err := RenderViewPNG(snap, view, defaultWidth, defaultHeight, outPath); err != nil {
			t.Fatalf("RenderViewPNG(%s): %v", view, err)
		}
		raw, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("read PNG %s: %v", outPath, err)
		}
		if len(raw) == 0 {
			t.Fatalf("empty PNG for view %s", view)
		}
		cfg, err := png.DecodeConfig(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("decode PNG %s: %v", outPath, err)
		}
		if cfg.Width != defaultWidth || cfg.Height != defaultHeight {
			t.Fatalf("unexpected PNG dimensions for %s: %dx%d", view, cfg.Width, cfg.Height)
		}
	}

	// Verify dark theme renders cleanly too.
	darkSnap := sampleSnapshot()
	darkSnap.Config.Theme = "dark"
	darkPath := filepath.Join(tmpDir, "chat-dark.png")
	if err := RenderViewPNG(darkSnap, TabChat, defaultWidth, defaultHeight, darkPath); err != nil {
		t.Fatalf("RenderViewPNG(dark): %v", err)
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

	fireAt, cronExpr, err := parseReminderSchedule("+30m", now)
	if err != nil || cronExpr != "" || fireAt == nil || !fireAt.Equal(now.Add(30*time.Minute)) {
		t.Fatalf("unexpected +30m parse: fireAt=%v cron=%q err=%v", fireAt, cronExpr, err)
	}

	fireAt, cronExpr, err = parseReminderSchedule("明天 09:00", now)
	if err != nil || cronExpr != "" || fireAt == nil || fireAt.Day() != 18 || fireAt.Hour() != 9 || fireAt.Minute() != 0 {
		t.Fatalf("unexpected 明天 09:00 parse: fireAt=%v cron=%q err=%v", fireAt, cronExpr, err)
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

func TestAllIconButtonsHaveAccessibleNames(t *testing.T) {
	snap := sampleSnapshot()
	for _, view := range []OverlayKind{TabChat, TabMemory, TabReminders, TabSettings, TabAgents} {
		st := NewStateFromSnapshot(snap, view)
		if view == TabMemory {
			st.SetExpandedCognition("c1")
		}
		tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
		for _, node := range tt.AccessAll() {
			if node.Role == ui.RoleButton && strings.TrimSpace(node.Name) == "" {
				t.Errorf("view %q has button without accessible name at %+v", view, node.Bounds)
			}
		}
		tt.Frame()
	}
}

func TestRenderEvidenceV2(t *testing.T) {
	outDir := strings.TrimSpace(os.Getenv("DOROTHY_RENDER_EVIDENCE_DIR"))
	if outDir == "" {
		t.Skip("set DOROTHY_RENDER_EVIDENCE_DIR to generate UI v2 evidence PNGs")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir %q: %v", outDir, err)
	}

	now := time.Date(2026, 12, 17, 17, 50, 0, 0, time.Local)
	snap := evidenceSnapshot(now)

	writePNG := func(name string, st *State, advance time.Duration) {
		t.Helper()
		st.nowFn = func() time.Time { return now }
		var imgBytes bytes.Buffer
		if advance > 0 {
			tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
			tt.Advance(advance)
			if err := png.Encode(&imgBytes, tt.Image()); err != nil {
				t.Fatalf("encode %s: %v", name, err)
			}
		} else {
			img := ui.Render(st.Render, defaultWidth, defaultHeight, 1)
			if err := png.Encode(&imgBytes, img); err != nil {
				t.Fatalf("encode %s: %v", name, err)
			}
		}
		path := filepath.Join(outDir, name)
		if err := os.WriteFile(path, imgBytes.Bytes(), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	// 1. chat.png (light)
	chatSt := NewStateFromSnapshot(snap, TabChat)
	chatSt.ApplyEvent(model.Event{
		Kind:      model.EventReminderNotification,
		Timestamp: time.Date(2026, 12, 17, 17, 48, 0, 0, time.Local),
		Reminder: &model.Reminder{
			ID:     "r-done",
			Text:   "主人，时间到了，记得去看看阳台窗户关没关。",
			Status: model.ReminderFired,
		},
	})
	writePNG("chat.png", chatSt, 0)

	// 2. empty.png (light)
	emptySnap := snap
	emptySnap.Messages = nil
	writePNG("empty.png", NewStateFromSnapshot(emptySnap, TabChat), 0)

	// 3. agents.png (light)
	writePNG("agents.png", NewStateFromSnapshot(snap, TabAgents), 0)

	// 4. memory.png (light, 认知 tab with v2->v1 history expanded)
	memSt := NewStateFromSnapshot(snap, TabMemory)
	memSt.SetExpandedCognition("c1")
	writePNG("memory.png", memSt, 0)

	// 5. reminders.png (light, 待提醒 + 已提醒)
	remSt := NewStateFromSnapshot(snap, TabReminders)
	remSt.reminderTextInput = "给妈妈打电话"
	writePNG("reminders.png", remSt, 0)

	// 6. settings.png (light)
	writePNG("settings.png", NewStateFromSnapshot(snap, TabSettings), 0)

	// 7. busy-dark.png (dark + active streaming steps + stop button)
	darkSnap := snap
	darkSnap.Config.Theme = "dark"
	busySt := NewStateFromSnapshot(darkSnap, TabChat)
	busySt.ApplyEvent(model.Event{
		Kind: model.EventStatusChanged,
		Status: &model.RuntimeStatus{
			Busy:    true,
			Harness: model.HarnessOpenCode,
			Model:   "deepseek-v4.1-flash",
		},
	})
	busySt.ApplyEvent(model.Event{
		Kind: model.EventTurnTool,
		Turn: &model.TurnEvent{
			Type:      model.TurnEventToolStart,
			ToolTitle: "doro_agreement_list",
		},
	})
	busySt.ApplyEvent(model.Event{
		Kind: model.EventTurnTool,
		Turn: &model.TurnEvent{
			Type:      model.TurnEventToolStart,
			ToolTitle: "doro_reminder_list",
		},
	})
	busySt.ApplyEvent(model.Event{
		Kind: model.EventTurnDelta,
		Turn: &model.TurnEvent{
			Type: model.TurnEventTextDelta,
			Text: "结论：我们目前只有一条长期规矩，下周三（12月23日）上海出差提醒已排好。",
		},
	})
	writePNG("busy-dark.png", busySt, 400*time.Millisecond)
}

func evidenceSnapshot(now time.Time) model.StateSnapshot {
	cfg := model.DefaultConfig("")
	cfg.Theme = "light"
	cfg.DataDir = `H:\Temp\dorothy-dev-home`
	cfg.Harness.Kind = model.HarnessOpenCode
	cfg.Harness.Model = "remote-magpie/deepseek-v4.1-flash"
	cfg.Harness.Effort = "low"
	cfg.Harness.MagpieURL = "http://127.0.0.1:3425"

	return model.StateSnapshot{
		Status: model.RuntimeStatus{
			Busy:             false,
			AgentConnected:   true,
			BrowserConnected: true,
			Harness:          model.HarnessOpenCode,
			Model:            "remote-magpie/deepseek-v4.1-flash",
			SegmentID:        "seg-20261217-01",
			ACPSessionID:     "acp-sess-8831",
			TurnCount:        6,
			EstimatedTokens:  4200,
			IPCAddr:          "http://127.0.0.1:43210",
		},
		Config: cfg,
		Agents: []model.DiscoveredAgent{
			{ID: "claude", Name: "Claude Code", Command: "claude-agent-acp", Installed: true},
			{
				ID:        "opencode",
				Name:      "OpenCode",
				Command:   "opencode",
				Args:      []string{"acp"},
				Installed: true,
				Probed:    true,
				Models: []model.ModelOption{
					{ID: "remote-magpie/deepseek-v4.1-flash", Name: "deepseek-v4.1-flash", Efforts: []string{"low", "medium", "high"}},
					{ID: "remote-magpie/claude-sonnet-4-5", Name: "claude-sonnet-4-5", Efforts: []string{"low", "medium", "high"}},
				},
				Efforts:       []string{"low", "medium", "high"},
				CurrentModel:  "remote-magpie/deepseek-v4.1-flash",
				CurrentEffort: "low",
			},
			{ID: "gemini", Name: "Gemini CLI", Command: "gemini", Args: []string{"--acp"}, Installed: true},
			{ID: "kimi", Name: "Kimi CLI", Command: "kimi", Installed: true},
			{ID: "agy", Name: "Antigravity", Command: "agy", Installed: true},
			{ID: "cursor", Name: "Cursor CLI", Command: "cursor-agent", Installed: true},
			{ID: "codex", Name: "Codex CLI", Command: "codex", Installed: false},
			{ID: "copilot", Name: "GitHub Copilot", Command: "gh", Installed: false},
			{ID: "devin", Name: "Devin CLI", Command: "devin", Installed: false},
		},
		Messages: []model.HistoryMessage{
			{
				ID:        "2026-12-17#001",
				Timestamp: now.Add(-15 * time.Minute),
				Speaker:   model.SpeakerMaster,
				Text:      "帮我用 doro browser 打开 http://127.0.0.1:1658/task，在输入框里填入 Dorothy-Phase1-OK，点“提交确认”按钮，截一张图，然后告诉我页面显示的结果是什么。",
			},
			{
				ID:        "2026-12-17#002",
				Timestamp: now.Add(-14 * time.Minute),
				Speaker:   model.SpeakerDot,
				Text:      "办好了。页面状态显示 **Submitted: Dorothy-Phase1-OK**。\n\n- 截图在 `H:\\Temp\\dorothy-dev-home\\acceptance\\workspace\\task-screenshot.png`\n- 页面标题是「Dorothy Phase 1 网页验收任务」，输入框里还留着刚填的验证码",
			},
			{
				ID:        "2026-12-17#003",
				Timestamp: now.Add(-5 * time.Minute),
				Speaker:   model.SpeakerMaster,
				Text:      "帮我用 doro agreement list 查一下我们定过的长期规矩，并结合你记得的我下周三出差安排，按规矩简洁回复我。",
			},
			{
				ID:        "2026-12-17#004",
				Timestamp: now.Add(-4 * time.Minute),
				Speaker:   model.SpeakerDot,
				Text:      "结论：目前只有一条长期规矩，出差安排照旧。\n\n- 规矩 a1：汇报先给结论，下面用短列表，不超过三条\n- 出差：下周三（12月23日）晚上去上海，住静安寺附近的酒店，提醒已排好",
			},
		},
		Agreements: []model.Agreement{
			{
				ID:          "a1",
				Text:        "汇报先给结论，下面用短列表，不超过三条",
				SourceMsgID: "2026-12-17#000",
				SourceQuote: "以后汇报进展都先给一句话结论，再列最多三条要点。",
				CreatedAt:   now.Add(-2 * time.Hour),
				UpdatedAt:   now.Add(-2 * time.Hour),
				Active:      true,
			},
		},
		Cognitions: []model.Cognition{
			{
				ID:        "c1",
				Text:      "主人喝咖啡只喝美式，不加奶，也不喝拿铁；冬天喝热美式，夏天喝冰美式。",
				Version:   2,
				Pinned:    true,
				Active:    true,
				CreatedAt: now.Add(-24 * time.Hour),
				UpdatedAt: now.Add(-3 * time.Minute),
				History: []model.CognitionVersion{
					{
						Version:   1,
						Text:      "主人喝咖啡只喝美式，不加奶，也不喝拿铁。",
						Reason:    "主人自述日常习惯",
						UpdatedAt: now.Add(-3 * time.Minute),
						Source:    "dot",
					},
					{
						Version:   2,
						Text:      "主人喝咖啡只喝美式，不加奶，也不喝拿铁；冬天喝热美式，夏天喝冰美式。",
						Reason:    "主人补充更新习惯",
						UpdatedAt: now.Add(-3 * time.Minute),
						Source:    "dream",
					},
				},
			},
			{
				ID:        "c2",
				Text:      "主人习惯上午专注做深度开发，下午处理会议和沟通。",
				Version:   1,
				Active:    true,
				UpdatedAt: now.Add(-3 * time.Minute),
			},
			{
				ID:        "c3",
				Text:      "主人出差订酒店偏爱安静、离地铁口近，还希望房间有宽敞办公桌和稳定高速网络。",
				Version:   2,
				Active:    true,
				UpdatedAt: now.Add(-3 * time.Minute),
			},
		},
		Reminders: []model.Reminder{
			{
				ID:        "r1",
				Text:      "今天晚上去上海出差，住静安寺附近的酒店",
				FireAt:    time.Date(2026, 12, 23, 15, 0, 0, 0, time.Local),
				Status:    model.ReminderActive,
				CreatedAt: now.Add(-1 * time.Hour),
				UpdatedAt: now.Add(-1 * time.Hour),
			},
			{
				ID:        "r2",
				Text:      "检查阳台窗户有没有关",
				FireAt:    time.Date(2026, 12, 17, 17, 48, 0, 0, time.Local),
				Status:    model.ReminderFired,
				CreatedAt: now.Add(-2 * time.Hour),
				UpdatedAt: now.Add(-2 * time.Minute),
			},
		},
		Dream: model.DreamState{
			LastDreamAt:           now.Add(-3 * time.Minute),
			CognitionStoreVersion: 3,
		},
	}
}
