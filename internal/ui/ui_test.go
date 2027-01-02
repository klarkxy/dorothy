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

	if !tt.HasText("我是桃乐丝。") || !tt.HasText("当前 Agent 不可用") {
		t.Fatalf("expected greeting and a recovery action for missing agent; texts=%v", tt.Texts())
	}
	if tt.HasText("明天 9 点提醒我开周会") {
		t.Fatalf("empty state must not show abstract canned suggestions; texts=%v", tt.Texts())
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
	if err := tt.Click("切换 Agent 与模型"); err != nil {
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
	// Effort slider must NOT appear before a concrete model is selected on this agent.
	if tt.HasText("思考强度") {
		t.Fatalf("expected effort slider hidden before concrete model selected; texts=%v", tt.Texts())
	}

	// Clicking a concrete model with CLI efforts dispatches CmdSwitchHarness and
	// keeps the popover open so the effort slider appears right away.
	if err := tt.Click("DS Flash"); err != nil {
		t.Fatalf("click DS Flash model: %v", err)
	}
	if st.ActiveOverlay() != OverlayAgentPicker {
		t.Fatalf("expected picker to stay open to show effort slider, got %q", st.ActiveOverlay())
	}
	if !tt.HasText("思考强度") {
		t.Fatalf("expected effort slider after concrete model selected; texts=%v", tt.Texts())
	}
	if err := tt.Click("完成"); err != nil {
		t.Fatalf("click 完成 to close picker: %v", err)
	}
	if st.ActiveOverlay() != OverlayNone {
		t.Fatalf("expected overlay closed after clicking 完成, got %q", st.ActiveOverlay())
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

	if err := tt.Click("工作台"); err != nil {
		t.Fatalf("click 工作台 trigger: %v", err)
	}
	if err := tt.Click("记忆"); err != nil {
		t.Fatalf("click 记忆 in drawer: %v", err)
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

	if err := tt.Click("工作台"); err != nil {
		t.Fatalf("click 工作台 trigger: %v", err)
	}
	if err := tt.Click("日程"); err != nil {
		t.Fatalf("click 日程 in drawer: %v", err)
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

	if err := tt.Click("工作台"); err != nil {
		t.Fatalf("click 工作台 trigger: %v", err)
	}
	if err := tt.Click("设置"); err != nil {
		t.Fatalf("click 设置 in drawer: %v", err)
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
	tt.Scroll(230, 500, 0, 240)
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

	if unsupported := iconDotAvatar.Unsupported(); len(unsupported) != 0 {
		t.Fatalf("dot-avatar.svg has unsupported SVG features in mygo: %v", unsupported)
	}

	iconImg := iconDotAvatar.Image(64, 64, nil)
	if iconImg == nil || iconImg.Bounds().Dx() != 64 || iconImg.Bounds().Dy() != 64 {
		t.Fatalf("expected a 64x64 rendered avatar")
	}
	pinkPixels := 0
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			r, g, b, a := iconImg.At(x, y).RGBA()
			if a > 0x8000 && r > 0xb000 && g < 0x9000 && b > 0x6000 {
				pinkPixels++
			}
		}
	}
	if pinkPixels < 120 {
		t.Fatalf("expected pink whale pixels in avatar, got only %d", pinkPixels)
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

	fireAt, cronExpr, err = parseReminderSchedule("weekdays 08:00", now)
	if err != nil || fireAt != nil || cronExpr != "weekdays 08:00" {
		t.Fatalf("unexpected weekdays parse: fireAt=%v cron=%q err=%v", fireAt, cronExpr, err)
	}

	fireAt, cronExpr, err = parseReminderSchedule("工作日 08:00", now)
	if err != nil || fireAt != nil || cronExpr != "weekdays 08:00" {
		t.Fatalf("unexpected 工作日 parse: fireAt=%v cron=%q err=%v", fireAt, cronExpr, err)
	}

	if _, _, err := parseReminderSchedule("not-a-time", now); err == nil {
		t.Fatalf("expected error for invalid schedule")
	}
}

func TestProcessVisibilityThinkingPlanAndTools(t *testing.T) {
	base := time.Date(2026, 12, 17, 15, 0, 0, 0, time.Local)
	snap := sampleSnapshot()
	snap.Messages = []model.HistoryMessage{
		{
			ID:        "m1",
			Timestamp: base,
			Speaker:   model.SpeakerMaster,
			Text:      "帮我打开验收页并截图",
		},
	}
	bridge := newFakeBridge(snap)
	st := NewState(bridge)
	now := base.Add(10 * time.Second)
	st.nowFn = func() time.Time { return now }
	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
	defer tt.Frame()

	// Stream thought, plan, and tools (completed, failed with detail, running).
	st.ApplyEvent(model.Event{
		Kind:      model.EventTurnDelta,
		Timestamp: base.Add(1 * time.Second),
		Turn: &model.TurnEvent{
			Type: model.TurnEventThoughtDelta,
			Text: "先打开页面确认输入框的位置，再填值提交。",
		},
	})
	st.ApplyEvent(model.Event{
		Kind:      model.EventTurnDelta,
		Timestamp: base.Add(5 * time.Second),
		Turn: &model.TurnEvent{
			Type: model.TurnEventThoughtDelta,
			Text: "最后读一下状态。",
		},
	})
	st.ApplyEvent(model.Event{
		Kind:      model.EventTurnPlan,
		Timestamp: base.Add(5 * time.Second),
		Turn: &model.TurnEvent{
			Type: model.TurnEventPlan,
			Plan: []model.PlanEntry{
				{Content: "打开验收页", Status: "completed"},
				{Content: "填入验证码并提交", Status: "completed"},
				{Content: "截图并读取页面状态", Status: "in_progress"},
				{Content: "回复结果", Status: "pending"},
			},
		},
	})
	st.ApplyEvent(model.Event{
		Kind:      model.EventTurnTool,
		Timestamp: base.Add(5 * time.Second),
		Turn: &model.TurnEvent{
			Type:       model.TurnEventToolStart,
			ToolCallID: "t1",
			ToolTitle:  "打开页面",
			ToolKind:   "read",
			ToolStatus: "running",
			ToolInput:  "127.0.0.1:1658/task",
		},
	})
	st.ApplyEvent(model.Event{
		Kind:      model.EventTurnTool,
		Timestamp: base.Add(7 * time.Second),
		Turn: &model.TurnEvent{
			Type:       model.TurnEventToolUpdate,
			ToolCallID: "t1",
			ToolStatus: "completed",
		},
	})
	st.ApplyEvent(model.Event{
		Kind:      model.EventTurnTool,
		Timestamp: base.Add(7 * time.Second),
		Turn: &model.TurnEvent{
			Type:       model.TurnEventToolStart,
			ToolCallID: "t2",
			ToolTitle:  "点击「提交确认」",
			ToolKind:   "edit",
			ToolStatus: "failed",
			ToolInput:  "#submit",
			ToolOutput: "element not interactable: #submit",
		},
	})
	st.ApplyEvent(model.Event{
		Kind:      model.EventTurnTool,
		Timestamp: base.Add(8 * time.Second),
		Turn: &model.TurnEvent{
			Type:       model.TurnEventToolStart,
			ToolCallID: "t3",
			ToolTitle:  "读取页面文字",
			ToolKind:   "read",
			ToolStatus: "in_progress",
			ToolInput:  "body",
		},
	})
	tt.Frame()

	// Thinking is collapsed by default; clicking header expands and re-collapses it.
	if tt.HasText("先打开页面确认输入框的位置") {
		t.Fatalf("expected thinking body collapsed by default; texts=%v", tt.Texts())
	}
	if err := tt.Click("思考了 4 秒"); err != nil {
		t.Fatalf("expand thinking block: %v", err)
	}
	if !tt.HasText("先打开页面确认输入框的位置") {
		t.Fatalf("expected thinking body after expanding; texts=%v", tt.Texts())
	}

	// Plan card renders title and done/total progress.
	if !tt.HasText("计划") || !tt.HasText("2 / 4") || !tt.HasText("截图并读取页面状态") {
		t.Fatalf("expected live plan card; texts=%v", tt.Texts())
	}

	// Tool activity card is expanded by default during streaming and shows summary + failure detail on click.
	if !tt.HasText("3 次工具") || !tt.HasText("1 运行中 · 1 失败") || !tt.HasText("失败") {
		t.Fatalf("expected live tool activity summary; texts=%v", tt.Texts())
	}
	if tt.HasText("element not interactable: #submit") {
		t.Fatalf("expected tool detail collapsed until row clicked; texts=%v", tt.Texts())
	}
	if err := tt.Click("点击「提交确认」"); err != nil {
		t.Fatalf("click failed tool row to expand detail: %v", err)
	}
	if !tt.HasText("element not interactable: #submit") {
		t.Fatalf("expected failed tool mono detail after clicking row; texts=%v", tt.Texts())
	}

	// Collapsing tool list hides rows cleanly.
	if err := tt.Click("3 次工具"); err != nil {
		t.Fatalf("collapse live tool list: %v", err)
	}
	if tt.HasText("读取页面文字") {
		t.Fatalf("expected tool rows hidden after collapsing list; texts=%v", tt.Texts())
	}

	// EventTurnDone clears live plan, tools, and thought.
	st.ApplyEvent(model.Event{Kind: model.EventTurnDone})
	tt.Frame()
	if len(st.StreamingPlan) != 0 || len(st.StreamingTools) != 0 || st.StreamingThought != "" {
		t.Fatalf("expected live streaming process state cleared on EventTurnDone")
	}
}

func TestStreamEventCardsSegmentReminderErrorAndWelcomeBack(t *testing.T) {
	base := time.Date(2026, 12, 17, 19, 10, 0, 0, time.Local)
	snap := sampleSnapshot()
	snap.Messages = []model.HistoryMessage{
		{
			ID:             "m-dot",
			Timestamp:      base,
			Speaker:        model.SpeakerDot,
			Text:           "好，出差前一天提醒你带充电器。",
			Thought:        "需要添加一个一次性提醒。",
			ThoughtSeconds: 2,
			Tools: []model.ToolStep{
				{
					ID:         "done-1",
					Title:      "添加提醒",
					Kind:       "edit",
					Status:     "completed",
					Input:      "带充电器",
					StartedAt:  base.Add(-2 * time.Second),
					FinishedAt: base.Add(-1 * time.Second),
				},
			},
		},
		{
			ID:             "m-seg",
			Timestamp:      base.Add(2 * time.Minute),
			Speaker:        model.SpeakerSystem,
			Kind:           model.MessageKindSegment,
			SegmentID:      "seg-20261217-05",
			RotationReason: "max_tokens",
		},
		{
			ID:         "m-rem",
			Timestamp:  base.Add(3 * time.Minute),
			Speaker:    model.SpeakerSystem,
			Kind:       model.MessageKindReminder,
			ReminderID: "rem-1",
			Text:       "该吃药了。",
		},
		{
			ID:        "m-me",
			Timestamp: base.Add(4 * time.Minute),
			Speaker:   model.SpeakerMaster,
			Text:      "帮我看看 GitHub 上有没有新通知",
		},
		{
			ID:        "m-err",
			Timestamp: base.Add(5 * time.Minute),
			Speaker:   model.SpeakerSystem,
			Kind:      model.MessageKindError,
			Text:      "OpenCode 没响应，已等 180 秒。",
		},
	}

	bridge := newFakeBridge(snap)
	st := NewState(bridge)
	// 2h14m after last message -> triggers welcome-back card with rotate option.
	now := base.Add(5*time.Minute + 2*time.Hour + 14*time.Minute)
	st.nowFn = func() time.Time { return now }
	tt := ui.NewTester(st.Render, defaultWidth, 920)
	defer tt.Frame()

	// Completed tool receipt starts collapsed, expands on click.
	if !tt.HasText("办妥 1 件事") {
		t.Fatalf("expected completed tool receipt header; texts=%v", tt.Texts())
	}
	if tt.HasText("添加提醒") {
		t.Fatalf("expected completed tool receipt collapsed by default; texts=%v", tt.Texts())
	}
	if err := tt.Click("办妥 1 件事"); err != nil {
		t.Fatalf("expand completed tool receipt: %v", err)
	}
	if !tt.HasText("添加提醒") {
		t.Fatalf("expected tool step after expanding completed receipt; texts=%v", tt.Texts())
	}

	// Segment divider expands to show segment ID.
	if !tt.HasText("第 5 段 · 上下文已满 · 19:12") {
		t.Fatalf("expected humanized segment divider; texts=%v", tt.Texts())
	}
	if tt.HasText("seg-20261217-05") {
		t.Fatalf("expected segment metadata collapsed initially; texts=%v", tt.Texts())
	}
	if err := tt.Click("第 5 段 · 上下文已满 · 19:12"); err != nil {
		t.Fatalf("expand segment divider: %v", err)
	}
	if !tt.HasText("seg-20261217-05") {
		t.Fatalf("expected segment ID after expanding divider; texts=%v", tt.Texts())
	}

	// Reminder card snooze enqueues CmdAddReminder (+10m) and collapses buttons.
	if !tt.HasText("该吃药了。") {
		t.Fatalf("expected reminder card text; texts=%v", tt.Texts())
	}
	if err := tt.Click("10 分钟后再提醒"); err != nil {
		t.Fatalf("click snooze on reminder card: %v", err)
	}
	if !tt.HasText("已确认") || tt.HasText("10 分钟后再提醒") {
		t.Fatalf("expected reminder card acknowledged after snooze; texts=%v", tt.Texts())
	}

	// Error row retry re-sends the last master message.
	if !tt.HasText("OpenCode 没响应，已等 180 秒。") {
		t.Fatalf("expected inline error row; texts=%v", tt.Texts())
	}
	if err := tt.Click("重试"); err != nil {
		t.Fatalf("click retry on error row: %v", err)
	}

	// Welcome-back card shows absence duration and rotates segment on click.
	if !tt.HasText("欢迎回来") || !tt.HasText("离开了 2 小时 14 分") {
		t.Fatalf("expected welcome-back card; texts=%v", tt.Texts())
	}
	if err := tt.Click("换段，重新开始"); err != nil {
		t.Fatalf("click rotate on welcome-back card: %v", err)
	}
	if tt.HasText("欢迎回来") {
		t.Fatalf("expected welcome-back card dismissed after action; texts=%v", tt.Texts())
	}

	cmds := bridge.Commands()
	if len(cmds) != 3 {
		t.Fatalf("expected 3 commands (snooze, retry, rotate), got %+v", cmds)
	}
	if cmds[0].Kind != model.CmdAddReminder || cmds[0].Text != "该吃药了。" || cmds[0].FireAt == nil || !cmds[0].FireAt.Equal(now.Add(10*time.Minute)) {
		t.Fatalf("expected CmdAddReminder(+10m), got %+v", cmds[0])
	}
	if cmds[1].Kind != model.CmdSendMessage || cmds[1].Text != "帮我看看 GitHub 上有没有新通知" {
		t.Fatalf("expected CmdSendMessage retry with last master text, got %+v", cmds[1])
	}
	if cmds[2].Kind != model.CmdRotateSegment {
		t.Fatalf("expected CmdRotateSegment from welcome-back card, got %+v", cmds[2])
	}
}

func TestSettingsV2ControlsAndMemoryDreamToggle(t *testing.T) {
	bridge := newFakeBridge(sampleSnapshot())
	st := NewState(bridge)
	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
	defer tt.Frame()

	if err := tt.Click("工作台"); err != nil {
		t.Fatalf("open workbench drawer: %v", err)
	}
	if err := tt.Click("设置"); err != nil {
		t.Fatalf("open settings: %v", err)
	}

	// 1. Address edit + save
	st.mu.Lock()
	st.addressInput = "老板"
	st.mu.Unlock()
	tt.Frame()
	if err := tt.Click("保存称呼"); err != nil {
		t.Fatalf("click 保存称呼: %v", err)
	}

	// 2. Font size stepper (+ then -)
	if err := tt.Click("增大字号"); err != nil {
		t.Fatalf("click 增大字号: %v", err)
	}
	if !tt.HasText("15") {
		t.Fatalf("expected font size 15; texts=%v", tt.Texts())
	}
	if err := tt.Click("减小字号"); err != nil {
		t.Fatalf("click 减小字号: %v", err)
	}

	// 3. Preview before committing a font change
	if err := tt.Click("对话字体"); err != nil {
		t.Fatalf("click 对话字体: %v", err)
	}
	if !tt.HasText("微软雅黑") || !tt.HasText("楷体") || len(bridge.Commands()) != 3 {
		t.Fatalf("preview should not apply a font; texts=%v", tt.Texts())
	}
	if err := tt.Click("选择字体 微软雅黑"); err != nil {
		t.Fatal(err)
	}

	// 4. Switches: ShowThought, SystemNotifications, EnableDeepUI
	if err := tt.Click("显示思考过程"); err != nil {
		t.Fatalf("toggle 显示思考过程: %v", err)
	}
	if err := tt.Click("系统通知"); err != nil {
		t.Fatalf("toggle 系统通知: %v", err)
	}
	if st.SystemNotificationsEnabled() {
		t.Fatalf("expected SystemNotificationsEnabled false after toggle")
	}
	if err := tt.Click("图表卡片"); err != nil {
		t.Fatalf("toggle 图表卡片: %v", err)
	}

	// 5. Memory page 自动整理 switch
	if err := tt.Click("返回对话"); err != nil {
		t.Fatalf("return to chat: %v", err)
	}
	if err := tt.Click("工作台"); err != nil {
		t.Fatalf("open workbench drawer for memory: %v", err)
	}
	if err := tt.Click("记忆"); err != nil {
		t.Fatalf("open memory: %v", err)
	}
	if err := tt.Click("自动整理"); err != nil {
		t.Fatalf("toggle 自动整理: %v", err)
	}

	cmds := bridge.Commands()
	if len(cmds) != 8 {
		t.Fatalf("expected 8 CmdUpdateConfig commands, got %d: %+v", len(cmds), cmds)
	}
	for i, cmd := range cmds {
		if cmd.Kind != model.CmdUpdateConfig || cmd.Config == nil {
			t.Fatalf("cmd[%d] expected CmdUpdateConfig, got %+v", i, cmd)
		}
	}
	if cmds[0].Config.Address != "老板" {
		t.Fatalf("expected Address=老板, got %q", cmds[0].Config.Address)
	}
	if cmds[1].Config.FontSize != 15 || cmds[2].Config.FontSize != 14 {
		t.Fatalf("unexpected font size progression: %d -> %d", cmds[1].Config.FontSize, cmds[2].Config.FontSize)
	}
	if cmds[3].Config.FontFamily != "Microsoft YaHei UI" {
		t.Fatalf("expected FontFamily=Microsoft YaHei UI, got %q", cmds[3].Config.FontFamily)
	}
	if cmds[4].Config.ShowThought {
		t.Fatalf("expected ShowThought=false")
	}
	if cmds[5].Config.SystemNotifications {
		t.Fatalf("expected SystemNotifications=false")
	}
	if cmds[6].Config.EnableDeepUI {
		t.Fatalf("expected EnableDeepUI=false")
	}
	if cmds[7].Config.Dream.Enabled {
		t.Fatalf("expected Dream.Enabled=false")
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
			if (node.Role == ui.RoleButton || node.Role == ui.RoleSwitch) && strings.TrimSpace(node.Name) == "" {
				t.Errorf("view %q has %v without accessible name at %+v", view, node.Role, node.Bounds)
			}
		}
		tt.Frame()
	}

	// Also verify process visibility & stream event views.
	now := time.Date(2026, 12, 17, 17, 50, 0, 0, time.Local)
	for name, st := range map[string]*State{
		"process": buildEvidenceProcessState(now),
		"events":  buildEvidenceEventsState(now),
	} {
		st.nowFn = func() time.Time { return now }
		tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
		for _, node := range tt.AccessAll() {
			if (node.Role == ui.RoleButton || node.Role == ui.RoleSwitch) && strings.TrimSpace(node.Name) == "" {
				t.Errorf("view %q has %v without accessible name at %+v", name, node.Role, node.Bounds)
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

	// 8. process.png (light: expanded thought + 4-step plan + 5 tools with failed expanded row)
	writePNG("process.png", buildEvidenceProcessState(now), 200*time.Millisecond)

	// 9. events.png (light: completed receipt + segment divider + welcome-back + reminder + error)
	writePNG("events.png", buildEvidenceEventsState(now), 0)
}

func buildEvidenceProcessState(now time.Time) *State {
	snap := evidenceSnapshot(now)
	snap.Messages = []model.HistoryMessage{
		{
			ID:        "p-1",
			Timestamp: now.Add(-12 * time.Second),
			Speaker:   model.SpeakerMaster,
			Text:      "帮我用 dorothy browser 打开 http://127.0.0.1:1658/task，填入 Dorothy-Phase1-OK，提交后截图告诉我结果。",
		},
	}
	st := NewStateFromSnapshot(snap, TabChat)
	st.nowFn = func() time.Time { return now }
	st.ApplyEvent(model.Event{
		Kind: model.EventStatusChanged,
		Status: &model.RuntimeStatus{
			Busy:    true,
			Harness: model.HarnessOpenCode,
			Model:   "remote-magpie/deepseek-v4.1-flash",
		},
	})
	st.ApplyEvent(model.Event{
		Kind:      model.EventTurnDelta,
		Timestamp: now.Add(-10 * time.Second),
		Turn: &model.TurnEvent{
			Type: model.TurnEventThoughtDelta,
			Text: "先打开页面确认输入框的位置，再填值提交。截图要存到工作目录，最后读一下页面状态文字。",
		},
	})
	st.ApplyEvent(model.Event{
		Kind:      model.EventTurnDelta,
		Timestamp: now.Add(-6 * time.Second),
		Turn:      &model.TurnEvent{Type: model.TurnEventThoughtDelta, Text: ""},
	})
	st.ApplyEvent(model.Event{
		Kind:      model.EventTurnPlan,
		Timestamp: now.Add(-6 * time.Second),
		Turn: &model.TurnEvent{
			Type: model.TurnEventPlan,
			Plan: []model.PlanEntry{
				{Content: "打开验收页", Status: "completed"},
				{Content: "填入验证码并提交", Status: "completed"},
				{Content: "截图并读取页面状态", Status: "in_progress"},
				{Content: "回复结果", Status: "pending"},
			},
		},
	})
	st.mu.Lock()
	st.StreamingTools = []model.ToolStep{
		{
			ID:         "t1",
			Title:      "打开页面",
			Kind:       "read",
			Status:     "completed",
			Input:      "127.0.0.1:1658/task",
			StartedAt:  now.Add(-9 * time.Second),
			FinishedAt: now.Add(-6900 * time.Millisecond),
		},
		{
			ID:         "t2",
			Title:      "点击「提交确认」",
			Kind:       "exec",
			Status:     "failed",
			Input:      "#submit",
			Output:     "element not interactable: #submit\n已改用按钮文字重新定位",
			StartedAt:  now.Add(-6800 * time.Millisecond),
			FinishedAt: now.Add(-6200 * time.Millisecond),
		},
		{
			ID:         "t3",
			Title:      "点击「提交确认」",
			Kind:       "exec",
			Status:     "completed",
			Input:      "text=提交确认",
			StartedAt:  now.Add(-6100 * time.Millisecond),
			FinishedAt: now.Add(-5500 * time.Millisecond),
		},
		{
			ID:         "t4",
			Title:      "写入截图",
			Kind:       "write",
			Status:     "completed",
			Input:      "task-screenshot.png",
			StartedAt:  now.Add(-5400 * time.Millisecond),
			FinishedAt: now.Add(-4500 * time.Millisecond),
		},
		{
			ID:        "t5",
			Title:     "读取页面文字",
			Kind:      "read",
			Status:    "in_progress",
			Input:     "body",
			StartedAt: now.Add(-1200 * time.Millisecond),
		},
	}
	st.ActiveToolTitle = "正在办事 · 读取网页"
	st.StreamingThoughtEndedAt = now.Add(-6 * time.Second)
	st.mu.Unlock()
	st.SetThoughtExpanded(streamDisclosureKey, true)
	st.SetToolRowExpanded(streamDisclosureKey+":t2", true)
	return st
}

func buildEvidenceEventsState(now time.Time) *State {
	snap := evidenceSnapshot(now)
	base := now.Add(-(2*time.Hour + 14*time.Minute))
	snap.Reminders = []model.Reminder{
		{
			ID:          "r-win",
			Text:        "检查阳台窗户有没有关",
			Status:      model.ReminderFired,
			LastFiredAt: base.Add(35 * time.Minute),
		},
	}
	snap.Messages = []model.HistoryMessage{
		{
			ID:        "e-1",
			Timestamp: base.Add(-4 * time.Minute),
			Speaker:   model.SpeakerDot,
			Text:      "好，出差前一天下午 1 点提醒你带充电器。",
			Tools: []model.ToolStep{
				{
					ID:         "rem-add",
					Title:      "添加提醒",
					Kind:       "edit",
					Status:     "completed",
					Input:      "dorothy reminder add",
					StartedAt:  base.Add(-5 * time.Minute),
					FinishedAt: base.Add(-4*time.Minute - 58*time.Second),
				},
			},
		},
		{
			ID:             "e-2",
			Timestamp:      base.Add(-3 * time.Minute),
			Speaker:        model.SpeakerSystem,
			Kind:           model.MessageKindSegment,
			SegmentID:      "seg-20261217-05",
			RotationReason: "max_tokens",
		},
		{
			ID:         "e-3",
			Timestamp:  base.Add(-2 * time.Minute),
			Speaker:    model.SpeakerSystem,
			Kind:       model.MessageKindReminder,
			ReminderID: "r-med",
			Text:       "主人，该吃药了。",
		},
		{
			ID:        "e-4",
			Timestamp: base.Add(-1 * time.Minute),
			Speaker:   model.SpeakerMaster,
			Text:      "帮我看看 GitHub 上有没有新通知",
		},
		{
			ID:        "e-5",
			Timestamp: base,
			Speaker:   model.SpeakerSystem,
			Kind:      model.MessageKindError,
			Text:      "OpenCode 没响应，已等 180 秒。\nagent prompt failed: context deadline exceeded",
		},
	}
	st := NewStateFromSnapshot(snap, TabChat)
	st.nowFn = func() time.Time { return now }
	return st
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
				Text:      "帮我用 dorothy browser 打开 http://127.0.0.1:1658/task，在输入框里填入 Dorothy-Phase1-OK，点“提交确认”按钮，截一张图，然后告诉我页面显示的结果是什么。",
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
				Text:      "帮我用 dorothy agreement list 查一下我们定过的长期规矩，并结合你记得的我下周三出差安排，按规矩简洁回复我。",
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

func TestDeepViewMarkdownIntegration(t *testing.T) {
	now := time.Date(2026, 12, 17, 21, 10, 0, 0, time.Local)
	snap := sampleSnapshot()
	snap.Config.EnableDeepUI = true
	snap.Messages = []model.HistoryMessage{
		{
			ID:        "2026-12-17#010",
			Timestamp: now.Add(-2 * time.Minute),
			Speaker:   model.SpeakerMaster,
			Text:      "下周三去上海，帮我在静安寺附近挑个酒店，按我平时的习惯来。",
		},
		{
			ID:        "2026-12-17#011",
			Timestamp: now.Add(-1 * time.Minute),
			Speaker:   model.SpeakerDot,
			Text: "按你的习惯筛了三家：安静、离地铁近、有像样的书桌。第一家最合适。\n\n```deepui\n" +
				"title = \"静安寺附近 · 12月23日一晚\"\n" +
				"root = Stack([tbl, tip, picks])\n" +
				"tbl = Table([Col(\"name\", \"酒店\"), Col(\"metro\", \"到地铁\"), Col(\"quiet\", \"安静\"), Col(\"price\", \"每晚\", \"currency\", \"CNY\")], [[\"静安瑞吉\", \"3 分钟\", Badge(\"高层静区\", \"good\"), 1280], [\"璞丽\", \"6 分钟\", Badge(\"园景\", \"good\"), 1650], [\"静安香格里拉\", \"1 分钟\", Badge(\"临街\", \"warn\"), 1150]], {highlightRows: [0]})\n" +
				"tip = Callout(\"香格里拉最近也最便宜，但你说过怕吵，临街房我不推荐。\", \"info\")\n" +
				"picks = Options([\"就订静安瑞吉\", \"换成璞丽\", \"再找找便宜点的\"])\n" +
				"```",
		},
	}

	bridge := newFakeBridge(snap)
	st := NewState(bridge)
	st.nowFn = func() time.Time { return now }

	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
	defer tt.Frame()
	tt.Frame()

	if !tt.HasText("静安寺附近 · 12月23日一晚") || !tt.HasText("静安瑞吉") {
		t.Fatalf("expected Deep View card rendered inside markdown reply; texts=%v", tt.Texts())
	}

	if outDir := os.Getenv("DOROTHY_RENDER_EVIDENCE_DIR"); outDir != "" {
		img := ui.Render(st.Render, defaultWidth, defaultHeight, 1)
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatalf("encode chat-deepview.png: %v", err)
		}
		if err := os.WriteFile(filepath.Join(outDir, "chat-deepview.png"), buf.Bytes(), 0o644); err != nil {
			t.Fatalf("write chat-deepview.png: %v", err)
		}
	}

	if err := tt.Click("就订静安瑞吉"); err != nil {
		t.Fatalf("click Deep View option button: %v", err)
	}
	st.mu.Lock()
	draft := st.chatInput
	st.mu.Unlock()
	if draft != "就订静安瑞吉" {
		t.Fatalf("expected composer draft filled with option text, got %q", draft)
	}
	if cmds := bridge.Commands(); len(cmds) != 0 {
		t.Fatalf("clicking Deep View option must not auto-send, got %+v", cmds)
	}

	// Disabling EnableDeepUI restores default markdown code block rendering.
	st.mu.Lock()
	st.config.EnableDeepUI = false
	st.mu.Unlock()
	tt.Frame()
	if tt.Click("就订静安瑞吉") == nil {
		t.Fatalf("expected interactive Deep View option button absent when EnableDeepUI=false")
	}
	if !tt.HasText("root = Stack") {
		t.Fatalf("expected raw deepui source code block when EnableDeepUI=false; texts=%v", tt.Texts())
	}
}

func TestModelFormattingSearchAndEffortSlider(t *testing.T) {
	// 1. Verify raw encoded model IDs are decoded into intuitive titles, providers, and badges.
	m1 := formatModelOption(model.ModelOption{ID: "m:minimax:MiniMax-M4:v:", Name: "M4"}, "MiniMax Code")
	if m1.Title != "M4" || m1.Subtitle != "MiniMax 官方" || len(m1.Badges) != 0 {
		t.Fatalf("unexpected M4 formatting: %+v", m1)
	}
	m2 := formatModelOption(model.ModelOption{ID: "m:minimax:MiniMax-M4:v:thinking", Name: "M4 · thinking"}, "MiniMax Code")
	if m2.Title != "M4" || m2.Subtitle != "MiniMax 官方" || len(m2.Badges) != 1 || m2.Badges[0] != "深度思考" {
		t.Fatalf("unexpected M4 thinking formatting: %+v", m2)
	}
	m3 := formatModelOption(model.ModelOption{ID: "m:custom_provider%3Amy-proxy:DeepSeek-V4:v:thinking"}, "MiniMax Code")
	if m3.Title != "DeepSeek-V4" || m3.Subtitle != "自定义 · my-proxy" || len(m3.Badges) != 1 || m3.Badges[0] != "深度思考" {
		t.Fatalf("unexpected custom_provider formatting: %+v", m3)
	}
	if got := compactModelName("m:custom_provider%3Amy-proxy:DeepSeek-V4:v:thinking"); strings.Contains(got, "m:") || strings.Contains(got, "%3A") || !strings.Contains(got, "DeepSeek-V4") {
		t.Fatalf("compactModelName leaked raw encoded slug: %q", got)
	}

	// P1-2: Cold-start Magpie/custom routing prefixes ("~" and "/") must strip
	// cleanly to the terminal model segment before async probe finishes.
	magpieID := "m:custom_provider%3Amagpie:remote-magpie~group~deepseek-v4.1-flash:v:thinking"
	m4 := formatModelOption(model.ModelOption{ID: magpieID}, "MiniMax Code")
	if m4.Title != "deepseek-v4.1-flash" || m4.Subtitle != "自定义 · magpie" || len(m4.Badges) != 1 || m4.Badges[0] != "深度思考" {
		t.Fatalf("unexpected Magpie cold-start formatting: %+v", m4)
	}
	if !matchesModelQuery(m4, "magpie") || !matchesModelQuery(m4, "deepseek") {
		t.Fatalf("expected Magpie model search to match both provider and model segment: %+v", m4)
	}
	if got := compactModelName(magpieID); got != "deepseek-v4.1-flash · 思考" {
		t.Fatalf("unexpected Magpie compactModelName: got %q want %q", got, "deepseek-v4.1-flash · 思考")
	}
	m5 := formatModelOption(model.ModelOption{ID: "m:openrouter:anthropic/claude-sonnet-4:v:thinking"}, "MiniMax Code")
	if m5.Title != "claude-sonnet-4" || m5.Subtitle != "OpenRouter" || len(m5.Badges) != 1 || m5.Badges[0] != "深度思考" {
		t.Fatalf("unexpected slash-routed model formatting: %+v", m5)
	}
	m6 := formatModelOption(model.ModelOption{ID: "remote-magpie~group~deepseek-v4.1-flash"}, "MiniMax Code")
	if m6.Title != "deepseek-v4.1-flash" || m6.Subtitle != "remote-magpie" {
		t.Fatalf("unexpected bare tilde-routed model formatting: %+v", m6)
	}
	m7 := formatModelOption(model.ModelOption{ID: magpieID, Name: compactModelName(magpieID)}, "MiniMax Code")
	if m7.Title != "deepseek-v4.1-flash" || len(m7.Badges) != 1 || m7.Badges[0] != "深度思考" {
		t.Fatalf("unexpected cold-start picker model formatting: %+v", m7)
	}
	// Regression: "/thinking" suffix must be stripped BEFORE lastModelSegment so
	// "M4/thinking" and "provider/M4/thinking" keep title "M4" + 深度思考 badge.
	for _, tc := range []model.ModelOption{
		{ID: "M4/thinking"},
		{ID: "provider/M4/thinking"},
		{ID: "m:minimax:M4:v:", Name: "M4/thinking"},
		{ID: "m:minimax:M4:v:", Name: "provider/M4/thinking"},
		{ID: "m:custom_provider%3Amagpie:remote-magpie~group~M4/thinking"},
	} {
		got := formatModelOption(tc, "MiniMax Code")
		if got.Title != "M4" || len(got.Badges) != 1 || got.Badges[0] != "深度思考" {
			t.Fatalf("formatModelOption(%+v) = %+v, want Title=\"M4\" and badge 深度思考", tc, got)
		}
	}

	// Verify cold-start composer chip and Agent Picker (before probe populates Models) never leak "remote-magpie~group~".
	coldSnap := sampleSnapshot()
	coldSnap.Config.Harness = model.HarnessConfig{Kind: model.HarnessMiniMax, Model: magpieID}
	coldSnap.Agents = []model.DiscoveredAgent{
		{ID: "minimax", Name: "MiniMax Code", Installed: true, Probed: false},
	}
	coldState := NewState(newFakeBridge(coldSnap))
	ttCold := ui.NewTester(coldState.Render, defaultWidth, defaultHeight)
	ttCold.Frame()
	if !ttCold.HasText("MiniMax · deepseek-v4.1-flash · 思考") {
		t.Fatalf("expected clean cold-start composer chip; texts=%v", ttCold.Texts())
	}
	for _, txt := range ttCold.Texts() {
		if strings.Contains(txt, "remote-magpie~group~") {
			t.Fatalf("routing prefix leaked into cold-start composer: %q", txt)
		}
	}
	coldState.SetOverlay(OverlayAgentPicker)
	ttCold.Frame()
	if !ttCold.HasText("deepseek-v4.1-flash") {
		t.Fatalf("expected clean cold-start model in Agent Picker; texts=%v", ttCold.Texts())
	}
	for _, txt := range ttCold.Texts() {
		if strings.Contains(txt, "remote-magpie~group~") {
			t.Fatalf("routing prefix leaked into cold-start Agent Picker: %q", txt)
		}
	}

	// 2. Verify search filtering + effort slider appearing only after concrete model selection.
	snap := sampleSnapshot()
	snap.Config.Theme = "dark"
	snap.Config.Harness = model.HarnessConfig{Kind: model.HarnessMiniMax}
	snap.Agents = []model.DiscoveredAgent{
		{ID: "claude", Name: "Claude Code", Installed: true, Probed: true},
		{
			ID:        "minimax",
			Name:      "MiniMax Code",
			Installed: true,
			Probed:    true,
			Efforts:   []string{"low", "medium", "high", "xhigh", "max", "ultra"},
			Models: []model.ModelOption{
				{ID: "m:minimax:MiniMax-M4:v:", Name: "M4"},
				{ID: "m:minimax:MiniMax-M4:v:thinking", Name: "M4 · thinking"},
				{ID: "m:minimax:DeepSeek-Flash-1214:v:", Name: "DeepSeek-Flash-1214"},
				{ID: "m:custom_provider%3Amagpie:Claude-Opus-4-5:v:thinking", Name: "Claude-Opus-4-5 · thinking"},
			},
		},
	}

	bridge := newFakeBridge(snap)
	st := NewState(bridge)
	st.SetOverlay(OverlayAgentPicker)
	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
	defer tt.Frame()
	tt.Frame()

	// CLI 默认 active -> effort slider must NOT show yet, raw "m:minimax:" must NOT show.
	if tt.HasText("思考强度") {
		t.Fatalf("expected effort slider hidden on CLI 默认; texts=%v", tt.Texts())
	}
	for _, txt := range tt.Texts() {
		if strings.Contains(txt, "m:minimax:") || strings.Contains(txt, "%3A") {
			t.Fatalf("raw encoded model slug leaked into UI: %q", txt)
		}
	}

	// Search filters models separator-agnostically ("opus45" matches "Claude-Opus-4-5").
	st.mu.Lock()
	st.pickerModelQuery = "opus45"
	st.mu.Unlock()
	tt.Frame()
	if !tt.HasText("Claude-Opus-4-5") || tt.HasText("DeepSeek-Flash-1214") {
		t.Fatalf("expected search filter to show only Claude-Opus-4-5; texts=%v", tt.Texts())
	}

	// Clear search and select a concrete model -> effort slider appears with all 6 CLI efforts.
	st.mu.Lock()
	st.pickerModelQuery = ""
	st.mu.Unlock()
	tt.Frame()
	if err := tt.Click("DeepSeek-Flash-1214"); err != nil {
		t.Fatalf("click DeepSeek-Flash-1214: %v", err)
	}
	if !tt.HasText("思考强度") || !tt.HasText("ultra") {
		t.Fatalf("expected effort slider with CLI levels including ultra; texts=%v", tt.Texts())
	}

	if outDir := os.Getenv("DOROTHY_RENDER_EVIDENCE_DIR"); outDir != "" {
		img := ui.Render(st.Render, defaultWidth, defaultHeight, 1)
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err == nil {
			_ = os.WriteFile(filepath.Join(outDir, "agents-minimax-dark.png"), buf.Bytes(), 0o644)
		}
	}

	// Click a CLI effort step label ("ultra") -> emits CmdSwitchHarness with Effort="ultra".
	if err := tt.Click("思考强度 ultra"); err != nil {
		t.Fatalf("click ultra effort step: %v", err)
	}
	cmds := bridge.Commands()
	last := cmds[len(cmds)-1]
	if last.Kind != model.CmdSwitchHarness || last.Harness == nil || last.Harness.Effort != "ultra" || last.Harness.Model != "m:minimax:DeepSeek-Flash-1214:v:" {
		t.Fatalf("expected CmdSwitchHarness(DeepSeek-Flash-1214, ultra), got %+v", last)
	}
}

func TestComposerPathAttachmentsAndMinimalEmpty(t *testing.T) {
	snap := sampleSnapshot()
	snap.Config.Theme = "dark"
	snap.Messages = nil
	bridge := newFakeBridge(snap)
	st := NewState(bridge)
	st.SetWindowControls(&WindowControls{
		PickImages: func(onPick func([]string)) {
			onPick([]string{`H:\Temp\shot.png`})
		},
		PickFolder: func(onPick func([]string)) {
			onPick([]string{`H:\Code\dorothy`})
		},
	})

	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
	defer tt.Frame()
	tt.Frame()

	if outDir := os.Getenv("DOROTHY_RENDER_EVIDENCE_DIR"); outDir != "" {
		img := ui.Render(st.Render, defaultWidth, defaultHeight, 1)
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err == nil {
			_ = os.WriteFile(filepath.Join(outDir, "empty-minimal-dark.png"), buf.Bytes(), 0o644)
		}
	}

	if err := tt.Click("添加图片路径"); err != nil {
		t.Fatalf("click 添加图片路径: %v", err)
	}
	if err := tt.Click("添加文件夹路径"); err != nil {
		t.Fatalf("click 添加文件夹路径: %v", err)
	}
	tt.Frame()

	if !tt.HasText("shot.png") || !tt.HasText("dorothy/") {
		t.Fatalf("expected attachment chips for image and folder; texts=%v", tt.Texts())
	}

	if outDir := os.Getenv("DOROTHY_RENDER_EVIDENCE_DIR"); outDir != "" {
		st.mu.Lock()
		st.chatInput = "帮我看看这张图和这个目录"
		st.mu.Unlock()
		tt.Frame()
		img := ui.Render(st.Render, defaultWidth, defaultHeight, 1)
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err == nil {
			_ = os.WriteFile(filepath.Join(outDir, "chat-attachments-dark.png"), buf.Bytes(), 0o644)
		}
		st.mu.Lock()
		st.chatInput = ""
		st.mu.Unlock()
		tt.Frame()
	}

	// Send with attachments even when text is empty.
	if err := tt.Click("发送"); err != nil {
		t.Fatalf("click 发送 with path attachments: %v", err)
	}
	cmds := bridge.Commands()
	if len(cmds) != 1 || cmds[0].Kind != model.CmdSendMessage {
		t.Fatalf("expected CmdSendMessage, got %+v", cmds)
	}
	if !strings.Contains(cmds[0].Text, `图片: H:\Temp\shot.png`) || !strings.Contains(cmds[0].Text, `文件夹: H:\Code\dorothy`) {
		t.Fatalf("expected outgoing message to carry paths for model tools, got %q", cmds[0].Text)
	}
	if tt.HasText("shot.png") || tt.HasText("dorothy/") {
		t.Fatalf("expected attachments cleared after send; texts=%v", tt.Texts())
	}
}

func TestDotAvatarAndSettingsPersonaEditor(t *testing.T) {
	if unsupported := iconDotAvatar.Unsupported(); len(unsupported) != 0 {
		t.Fatalf("dot-avatar.svg unsupported features: %v", unsupported)
	}

	snap := sampleSnapshot()
	bridge := newFakeBridge(snap)
	st := NewState(bridge)
	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
	defer tt.Frame()
	tt.Frame()

	if !tt.HasText("桃乐丝") {
		t.Fatalf("expected header title 桃乐丝; texts=%v", tt.Texts())
	}

	// Open Settings and expand the collapsible 人设 row.
	st.SetOverlay(OverlaySettings)
	tt.Frame()
	if !tt.HasText("桃乐丝") || !tt.HasText("人设") || !tt.HasText("默认") {
		t.Fatalf("expected 桃乐丝 / 人设 / 默认 in settings; texts=%v", tt.Texts())
	}
	if err := tt.Click("人设"); err != nil {
		t.Fatalf("click 人设 row to expand: %v", err)
	}
	if !tt.HasText("保存人设") || !tt.HasText("恢复默认") {
		t.Fatalf("expected persona editor controls after expanding; texts=%v", tt.Texts())
	}

	if outDir := os.Getenv("DOROTHY_RENDER_EVIDENCE_DIR"); outDir != "" {
		img := ui.Render(st.Render, defaultWidth, defaultHeight, 1)
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err == nil {
			_ = os.WriteFile(filepath.Join(outDir, "settings-persona.png"), buf.Bytes(), 0o644)
		}
		st.mu.Lock()
		st.config.Theme = "dark"
		st.mu.Unlock()
		tt.Frame()
		imgDark := ui.Render(st.Render, defaultWidth, defaultHeight, 1)
		buf.Reset()
		if err := png.Encode(&buf, imgDark); err == nil {
			_ = os.WriteFile(filepath.Join(outDir, "settings-persona-dark.png"), buf.Bytes(), 0o644)
		}
		st.mu.Lock()
		st.config.Theme = "light"
		st.mu.Unlock()
		tt.Frame()
	}

	// Edit persona and save.
	customPersona := "你是桃乐丝，说话干脆利落，爱吃欧润吉。"
	st.mu.Lock()
	st.personaInput = customPersona
	st.mu.Unlock()
	tt.Frame()

	if err := tt.Click("保存人设"); err != nil {
		t.Fatalf("click 保存人设: %v", err)
	}
	cmds := bridge.Commands()
	if len(cmds) == 0 {
		t.Fatalf("expected CmdUpdateConfig on 保存人设")
	}
	last := cmds[len(cmds)-1]
	if last.Kind != model.CmdUpdateConfig || last.Config == nil || last.Config.Persona != customPersona {
		t.Fatalf("expected CmdUpdateConfig with custom persona, got %+v", last)
	}
	if !tt.HasText("已自定义") {
		t.Fatalf("expected 已自定义 status after saving custom persona; texts=%v", tt.Texts())
	}

	// Reset back to default persona.
	if err := tt.Click("恢复默认"); err != nil {
		t.Fatalf("click 恢复默认: %v", err)
	}
	cmds = bridge.Commands()
	last = cmds[len(cmds)-1]
	if last.Kind != model.CmdUpdateConfig || last.Config == nil || last.Config.Persona != "" {
		t.Fatalf("expected CmdUpdateConfig clearing persona to default, got %+v", last)
	}
	if !tt.HasText("默认") {
		t.Fatalf("expected 默认 status after reset; texts=%v", tt.Texts())
	}
}
