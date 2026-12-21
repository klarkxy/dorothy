package ui

import (
	"testing"

	"dorothy/internal/model"
)

func BenchmarkStreamProjection(b *testing.B) {
	snap := sampleSnapshot()
	snap.Tasks = make([]model.ManagedTask, 128)
	st := NewStateFromSnapshot(snap, OverlayNone)
	defer st.Shutdown()
	text := model.Event{Kind: model.EventTurnDelta, Turn: &model.TurnEvent{Type: model.TurnEventTextDelta, Text: "流式正文片段"}}
	thought := model.Event{Kind: model.EventTurnDelta, Turn: &model.TurnEvent{Type: model.TurnEventThoughtDelta, Text: "思考片段"}}
	b.ReportAllocs()
	for b.Loop() {
		for i := 0; i < 1024; i++ {
			st.ApplyEvent(thought)
			st.ApplyEvent(text)
		}
		st.ApplyEvent(model.Event{Kind: model.EventTurnDone})
	}
}

func TestStreamRecoveryDropsOnlyObsoletePreview(t *testing.T) {
	snap := sampleSnapshot()
	snap.InstanceID = "a"
	snap.LastEventSeq = 1
	st := NewStateFromSnapshot(snap, OverlayNone)
	defer st.Shutdown()
	st.SetChatDraft("不清空")
	delta := func(seq uint64, kind, fragment string) {
		st.ApplyEvent(model.Event{Seq: seq, InstanceID: "a", Kind: model.EventTurnDelta, Turn: &model.TurnEvent{Type: kind, Text: fragment}})
	}
	delta(2, model.TurnEventTextDelta, "甲")
	delta(3, model.TurnEventThoughtDelta, "独立思考")
	st.ApplyEvent(model.Event{Kind: model.EventError, Error: "core_offline: transient"})
	st.ApplyEvent(model.Event{Kind: eventCoreReconnected})
	delta(4, model.TurnEventTextDelta, "乙")
	if st.StreamingText != "甲乙" || st.StreamingThought != "独立思考" || st.activeStreamAborted {
		t.Fatal("reconnect damaged live turn")
	}
	snap.LastEventSeq = 9
	snap.Messages = append(snap.Messages, model.HistoryMessage{Speaker: model.SpeakerDot, Text: "甲乙丙", ID: "final"})
	st.ApplyEvent(model.Event{Kind: model.EventSnapshot, Snapshot: &snap})
	if st.StreamingText != "" || st.StreamingThought != "" || st.streamingActive || st.activeStreamTurnID != "" {
		t.Fatal("old preview left visible after full recovery")
	}
	old := snap
	old.LastEventSeq = 5
	old.Messages = nil
	st.Hydrate(old)
	st.ApplyEvent(model.Event{Kind: model.EventSnapshot, Snapshot: &old})
	if len(st.Messages()) != len(snap.Messages) {
		t.Fatal("stale snapshot rolled back history")
	}
	delta(10, model.TurnEventTextDelta, "新")
	if st.StreamingText != "新" {
		t.Fatalf("previous stream leaked: %q", st.StreamingText)
	}
	snap.InstanceID = "b"
	snap.LastEventSeq = 1
	snap.Status.Busy = true
	st.Hydrate(snap)
	if st.StreamingText != "" || st.LastEventSeq() != 1 || st.ChatDraft() != "不清空" {
		t.Fatal("restart failed to separate stream and draft")
	}
}
