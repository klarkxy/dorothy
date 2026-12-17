package ui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/model"
)

func TestCompactQueuedSend(t *testing.T) {
	snap := sampleSnapshot()
	snap.Status.Busy = true
	snap.Status.PendingQueue = 2
	snap.Config.Theme = "dark"
	snap.Config.FontSize = model.MaxFontSize
	snap.Agents[0].Name = strings.Repeat("Long Agent ", 8)
	bridge := newFakeBridge(snap)
	st := NewState(bridge)
	st.reminderBanner = strings.Repeat("长提醒。", 120)
	st.errorBanner = strings.Repeat("连接错误。", 120)
	for i := 0; i < 12; i++ {
		st.AddAttachments([]string{fmt.Sprintf("/tmp/很长的文件名称-会议记录-%02d.txt", i)}, attachFile)
	}
	tt := ui.NewTester(st.Render, minWidth, minHeight)
	tt.Type(strings.Repeat("继续处理", 30))
	if !tt.HasText("排队中 · 2 项") || !tt.HasText("已附加 12 个路径") {
		t.Fatal(tt.Texts())
	}
	if err := tt.Click("排队发送"); err != nil {
		t.Fatal(err)
	}
	cmds := bridge.Commands()
	if len(cmds) != 1 || cmds[0].Kind != model.CmdSendMessage || !strings.Contains(cmds[0].Text, "继续处理") || strings.Count(cmds[0].Text, "会议记录") != 12 || len(st.attachments) != 0 || st.chatInput != "" {
		t.Fatalf("unexpected queued message: %+v", cmds)
	}
	if err := tt.Click("停止"); err != nil {
		t.Fatal(err)
	}
	if cmds = bridge.Commands(); len(cmds) != 2 || cmds[1].Kind != model.CmdCancelTurn {
		t.Fatalf("stop action lost: %+v", cmds)
	}
}

func TestNoInstalledAgentSetup(t *testing.T) {
	snap := sampleSnapshot()
	snap.Status.AgentConnected = false
	snap.Messages = nil
	snap.Agents = snap.Agents[3:]
	bridge := newFakeBridge(snap)
	st := NewState(bridge)
	tt := ui.NewTester(st.Render, minWidth, minHeight)
	if tt.HasText("已连接") || !tt.HasText("需要选择 Agent") {
		t.Fatal(tt.Texts())
	}
	if err := tt.Click("添加自定义 Agent"); err != nil {
		t.Fatal(err)
	}
	if !tt.HasText("添加自定义 ACP") {
		t.Fatal(tt.Texts())
	}
	tt.Key(0, ui.KeyEscape)
	if !tt.HasText("本机 Agent") {
		t.Fatal(tt.Texts())
	}
	tt.Key(0, ui.KeyEscape)
	if st.ActiveOverlay() != OverlayNone || len(bridge.Commands()) != 0 {
		t.Fatal("closing setup should return to chat without switching")
	}
}

func TestPickerReturnsToSettingsAndPreservesDrafts(t *testing.T) {
	snap := sampleSnapshot()
	bridge := newFakeBridge(snap)
	st := NewState(bridge)
	st.SetOverlay(OverlaySettings)
	st.personaInput = "新的人设草稿"
	st.magpieURLInput = "https://draft.local"
	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
	if err := tt.Click("深色"); err != nil {
		t.Fatal(err)
	}
	if len(bridge.Commands()) != 1 {
		t.Fatal("expected one theme change")
	}
	cfg := bridge.Commands()[0].Config
	st.ApplyEvent(model.Event{Kind: model.EventConfigChanged, Config: cfg})
	if !tt.HasText("未保存") || st.personaInput != "新的人设草稿" || st.magpieURLInput != "https://draft.local" || cfg.Persona != "" || cfg.Harness.MagpieURL != snap.Config.Harness.MagpieURL {
		t.Fatal("drafts must survive an unrelated save and not be sent with it")
	}
	for _, action := range []string{"完成", "CLI 默认", "Esc"} {
		if err := tt.Click("Claude Code"); err != nil {
			t.Fatal(err)
		}
		if action == "Esc" {
			tt.Key(0, ui.KeyEscape)
		} else if err := tt.Click(action); err != nil {
			t.Fatal(err)
		}
		if st.ActiveOverlay() != OverlaySettings || !tt.HasText("她怎么称呼你") {
			t.Fatalf("%s did not return to settings", action)
		}
	}
}

func TestJumpToLatest(t *testing.T) {
	snap := sampleSnapshot()
	snap.Messages = nil
	for i := 0; i < 40; i++ {
		snap.Messages = append(snap.Messages, model.HistoryMessage{ID: fmt.Sprint(i), Text: fmt.Sprintf("历史消息 %d", i), Speaker: model.SpeakerMaster})
	}
	st := NewState(newFakeBridge(snap))
	tt := ui.NewTester(st.Render, minWidth, minHeight)
	tt.Frame()
	if tt.HasText("回到最新") {
		t.Fatal("unnecessary control at end")
	}
	tt.Scroll(150, 250, 0, -400)
	tt.Frame()
	if err := tt.Click("回到最新"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !st.chatList.AtEnd() || tt.HasText("回到最新") {
		t.Fatal(tt.Texts())
	}
}
