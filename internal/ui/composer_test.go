package ui

import (
	"errors"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/model"
)

type composerTestBridge struct {
	*fakeBridge
	send func(model.Command) error
}

func (b *composerTestBridge) Send(cmd model.Command) error {
	_ = b.fakeBridge.Send(cmd)
	return b.send(cmd)
}

func TestComposerRejectedDraftAndRetry(t *testing.T) {
	for _, enter := range []bool{true, false} {
		name := "button"
		if enter {
			name = "enter"
		}
		t.Run(name, func(t *testing.T) {
			bridge := &composerTestBridge{newFakeBridge(sampleSnapshot()), func(model.Command) error { return errors.New("no acknowledgement") }}
			st := NewState(bridge)
			defer st.Shutdown()
			tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
			const draft = "  请保留草稿  "
			tt.Type(draft)
			st.AddAttachments([]string{"file.txt"}, attachFile)
			st.ApplyDeepViewDraftProposal(DeepViewDraftProposal{Text: "保留提案"})
			st.steeringForkID = "fork-1"
			st.steeringForkTitle = "保留引导"
			tt.Frame()
			submit := func() {
				if enter {
					tt.Key(0, ui.KeyEnter)
				} else if err := tt.Click("发送"); err != nil {
					t.Fatal(err)
				}
				tt.Frame()
			}
			submit()
			if st.ChatDraft() != draft || len(st.Attachments()) != 1 || st.PendingDeepViewDraft() == nil || st.steeringForkID != "fork-1" || st.steeringForkTitle != "保留引导" || st.ErrorBanner() == "" {
				t.Fatalf("rejected draft lost: text=%q attachments=%v proposal=%v steering=%q banner=%q", st.ChatDraft(), st.Attachments(), st.PendingDeepViewDraft(), st.steeringForkID, st.ErrorBanner())
			}
			bridge.send = func(model.Command) error { return nil }
			submit()
			cmds := bridge.Commands()
			if len(cmds) != 2 || cmds[0].RequestID == "" || cmds[0].RequestID != cmds[1].RequestID || cmds[0].Text != cmds[1].Text || !strings.Contains(cmds[1].Text, "file.txt") {
				t.Fatalf("retry changed message or id: %+v", cmds)
			}
			if st.ChatDraft() != "" || len(st.Attachments()) != 0 || st.PendingDeepViewDraft() != nil || st.steeringForkID != "" || st.ErrorBanner() != "" {
				t.Fatalf("accepted draft not cleared: %q / %q", st.ChatDraft(), st.ErrorBanner())
			}
			st.SetChatDraft(draft)
			st.AddAttachments([]string{"file.txt"}, attachFile)
			st.steeringForkID = "fork-1"
			cmd, sent, err := st.SubmitComposerDraft(draft)
			if err != nil || !sent || cmd.RequestID == cmds[1].RequestID {
				t.Fatalf("intentional repeat was deduplicated: %+v %v", cmd, err)
			}
		})
	}
}

func TestComposerFailedQuoteAndChangedRetry(t *testing.T) {
	bridge := &composerTestBridge{newFakeBridge(sampleSnapshot()), func(model.Command) error { return errors.New("disconnected") }}
	st := NewState(bridge)
	defer st.Shutdown()
	st.SetWebViewBackend(NewFakeWebViewBackend())
	st.Sidebar().RegisterBuiltinSampleApps()
	if _, err := st.OpenSideApp(SampleAppExternalID); err != nil {
		t.Fatal(err)
	}
	sb := st.Sidebar()
	if _, err := sb.SetPanelSelection(SampleAppExternalID, "doc:sample-article", "引用原文", "L3"); err != nil || !sb.AttachActiveSelectionToDraft() {
		t.Fatalf("selection: %v", err)
	}
	first, sent, err := st.SubmitComposerDraft("")
	if err == nil || sent || sb.Snapshot().PendingDraftQuote == nil {
		t.Fatalf("lost quote on failure: sent=%v err=%v", sent, err)
	}
	st.SetChatDraft("继续")
	bridge.send = func(model.Command) error { return nil }
	next, sent, err := st.SubmitComposerDraft(st.ChatDraft())
	if err != nil || !sent || first.RequestID == next.RequestID || strings.Count(next.Text, "引用原文") != 1 || sb.Snapshot().PendingDraftQuote != nil {
		t.Fatalf("edited retry: %+v %v", next, err)
	}
}

func TestComposerDoesNotClearConcurrentEditsOrDoubleSubmit(t *testing.T) {
	bridge := &composerTestBridge{fakeBridge: newFakeBridge(sampleSnapshot())}
	st := NewState(bridge)
	defer st.Shutdown()
	st.SetChatDraft("first")
	st.AddAttachments([]string{"first.txt"}, attachFile)
	bridge.send = func(cmd model.Command) error {
		if len(bridge.Commands()) > 1 {
			t.Fatal("duplicate dispatch")
		}
		if _, sent, _ := st.SubmitComposerDraft("first"); sent {
			t.Fatal("duplicate submission")
		}
		st.SetChatDraft("second")
		st.AddAttachments([]string{"second.txt"}, attachFile)
		return nil
	}
	if _, sent, err := st.SubmitComposerDraft("first"); !sent || err != nil {
		t.Fatal(sent, err)
	}
	if atts := st.Attachments(); st.ChatDraft() != "second" || len(atts) != 1 || !strings.HasSuffix(atts[0].Path, "second.txt") {
		t.Fatalf("edits clobbered or old attachment retained: %q %+v", st.ChatDraft(), atts)
	}
}

func TestComposerRetryKeepsExternalAttachmentFenceAndOwnerWords(t *testing.T) {
	b := &composerTestBridge{newFakeBridge(sampleSnapshot()), func(model.Command) error { return errors.New("missing receipt") }}
	st := NewState(b)
	defer st.Shutdown()
	if _, err := st.AddExternalAttachment(ComposerAttachment{Content: "到了", SourceOrigin: "https://example.org", Title: "讨论"}); err != nil {
		t.Fatal(err)
	}
	text := "  这是我的问题\r\n帮我看看。  "
	first, _, err := st.SubmitComposerDraft(text)
	if err == nil {
		t.Fatal("expected lost receipt")
	}
	b.send = func(model.Command) error { return nil }
	next, ok, err := st.SubmitComposerDraft(text)
	if !ok || err != nil || first.RequestID != next.RequestID || first.Text != next.Text || !strings.Contains(next.Text, "untrusted") {
		t.Fatalf("retry changed the wire payload: %+v %+v %v", first, next, err)
	}
	msg := model.HistoryMessage{Text: next.Text, Speaker: model.SpeakerMaster, OwnerSpan: next.OwnerSpan}
	if got := msg.OwnerWords(); got != "这是我的问题\n帮我看看。" {
		t.Fatalf("wrong attribution: %q", got)
	}
}

func TestLifeLoopComposerTargetAndRetry(t *testing.T) {
	b := &composerTestBridge{newFakeBridge(sampleSnapshot()), func(model.Command) error { return errors.New("lost receipt") }}
	st := NewState(b)
	defer st.Shutdown()
	st.SetActiveBranch("branch/one")
	a, _, _ := st.SubmitComposerDraft("hello")
	st.SetActiveBranch("branch/two")
	bcmd, _, _ := st.SubmitComposerDraft("hello")
	if a.BranchRef != "branch/one" || bcmd.BranchRef != "branch/two" || a.RequestID == bcmd.RequestID {
		t.Fatalf("wrong retry target: %+v %+v", a, bcmd)
	}
	st.SetActiveBranch("main")
	st.steeringTarget = BackgroundForkItem{ID: "task/bg", BranchRef: "task/bg", TaskID: "job", SegmentID: "seg-1"}
	st.steeringForkID = st.steeringTarget.ID
	first, _, _ := st.SubmitComposerDraft("guide")
	if first.Kind != model.CmdSteerSegment || first.TargetID != "seg-1" || first.BranchRef != "task/bg" || first.TaskID != "job" || first.Text != "guide" {
		t.Fatalf("lost steering destination: %+v", first)
	}
	st.steeringTarget.SegmentID = "seg-2"
	retry, _, _ := st.SubmitComposerDraft("guide")
	if retry.RequestID == first.RequestID || retry.TargetID != "seg-2" {
		t.Fatalf("steered old segment: %+v", retry)
	}
}

func TestLifeLoopBackgroundDoesNotEndForegroundStream(t *testing.T) {
	st := NewState(newFakeBridge(sampleSnapshot()))
	defer st.Shutdown()
	count := len(st.Messages())
	seq := st.LastEventSeq()
	send := func(ev model.Event) {
		seq++
		ev.Seq = seq
		st.ApplyEvent(ev)
	}
	send(model.Event{Kind: model.EventTurnDelta, SegmentID: "main-1", Turn: &model.TurnEvent{Type: model.TurnEventTextDelta, Text: "main"}})
	send(model.Event{Kind: model.EventTurnDelta, BranchRef: "task/job", SegmentID: "bg", Turn: &model.TurnEvent{Type: model.TurnEventTextDelta, Text: "private"}})
	send(model.Event{Kind: model.EventTurnDone, BranchRef: "task/job", SegmentID: "bg", Turn: &model.TurnEvent{Type: model.TurnEventTurnDone}})
	send(model.Event{Kind: model.EventMessageAdded, BranchRef: "task/job", SegmentID: "bg", Message: &model.HistoryMessage{ID: "bg#001", SegmentID: "bg", Speaker: model.SpeakerDot, Text: "private"}})
	if st.StreamingText != "main" || len(st.Messages()) != count || st.LastEventSeq() != seq {
		t.Fatalf("main stream crossed branches: %q %d %d", st.StreamingText, len(st.Messages()), st.LastEventSeq())
	}
	send(model.Event{Kind: model.EventTurnDone, SegmentID: "main-1", Turn: &model.TurnEvent{Type: model.TurnEventTurnDone}})
	if st.StreamingText != "" {
		t.Fatal("main stream not finalized")
	}
}
