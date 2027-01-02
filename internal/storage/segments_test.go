package storage

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"dorothy/internal/model"
)

func TestSegmentDocStoreSandwichSealedReadOnlyAndRebuild(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "dorothy.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hlog, err := NewHistoryLog(filepath.Join(dir, "history"))
	if err != nil {
		t.Fatalf("NewHistoryLog: %v", err)
	}
	docs := hlog.Segments()

	mainBr, mainNode, err := st.EnsureMainSegmentGraph(model.HarnessClaude, "claude-test", dir, docs)
	if err != nil {
		t.Fatalf("EnsureMainSegmentGraph: %v", err)
	}
	if mainBr.Ref != "main" || mainBr.FullRef != "refs/heads/main" || mainNode.SegmentID == "" {
		t.Fatalf("unexpected main graph: br=%+v node=%+v", mainBr, mainNode)
	}

	// Write master, fork-brief, steer, dot, merge, and system messages; verify D41 provenance only accepts master!
	mMaster, err := docs.AppendSegmentMessage(mainNode, model.HistoryMessage{
		Speaker: model.SpeakerMaster,
		Text:    "Always prefer atomic bbolt transactions.",
	})
	if err != nil {
		t.Fatalf("append master: %v", err)
	}
	if _, err := hlog.VerifyMasterMessage(mMaster.ID); err != nil {
		t.Fatalf("VerifyMasterMessage rejected genuine master message %q: %v", mMaster.ID, err)
	}

	for _, sp := range []model.Speaker{model.SpeakerForkBrief, model.SpeakerSteer, model.SpeakerDot, model.SpeakerMerge, model.SpeakerSystem} {
		m, err := docs.AppendSegmentMessage(mainNode, model.HistoryMessage{
			Speaker:            sp,
			Text:               "non-master role " + string(sp),
			AnchorMasterMsgID:  mMaster.ID,
			SourceSegmentID:    mainNode.SegmentID,
			MergeFromSegmentID: "seg-9999",
		})
		if err != nil {
			t.Fatalf("append %s: %v", sp, err)
		}
		if _, vErr := hlog.VerifyMasterMessage(m.ID); !errors.Is(vErr, ErrInvalidSourceMessage) {
			t.Fatalf("expected ErrInvalidSourceMessage for speaker %s, got %v", sp, vErr)
		}
	}

	// Seal the segment with a handoff footer and verify subsequent appends fail with ErrSegmentSealed.
	handoff := model.SegmentHandoff{
		SegmentID: mainNode.SegmentID,
		Source:    "model-cached",
		Summary:   "Completed P2-07 storage verification.",
		Artifacts: []string{"internal/storage/segments.go"},
		CreatedAt: time.Now().UTC(),
	}
	sealedNode, _, err := st.SealSegmentAtomic(mainNode.SegmentID, nil, handoff, false)
	if err != nil {
		t.Fatalf("SealSegmentAtomic: %v", err)
	}
	if _, err := docs.WriteSegmentHandoffAndSeal(sealedNode, handoff); err != nil {
		t.Fatalf("WriteSegmentHandoffAndSeal: %v", err)
	}

	if _, err := docs.AppendSegmentMessage(mainNode, model.HistoryMessage{
		Speaker: model.SpeakerMaster,
		Text:    "Write after seal must fail",
	}); !errors.Is(err, ErrSegmentSealed) {
		t.Fatalf("expected ErrSegmentSealed on write to sealed segment file, got %v", err)
	}

	// Open a fresh empty bbolt store and rebuild the segment DAG index purely from history/segments/!
	st2, err := Open(filepath.Join(t.TempDir(), "rebuilt.db"))
	if err != nil {
		t.Fatalf("Open rebuilt.db: %v", err)
	}
	defer func() { _ = st2.Close() }()

	restored, err := st2.RebuildSegmentIndexFromDocs(docs)
	if err != nil || restored != 1 {
		t.Fatalf("expected 1 restored segment from docs, got restored=%d err=%v", restored, err)
	}
	rebuilt, ok, err := st2.GetSegmentNode(mainNode.SegmentID)
	if err != nil || !ok {
		t.Fatalf("GetSegmentNode after rebuild: ok=%v err=%v", ok, err)
	}
	if rebuilt.Status != model.SegmentStatusSealed || rebuilt.Handoff == nil || rebuilt.Handoff.Source != "model-cached" {
		t.Fatalf("rebuilt segment lost sealed handoff metadata: %+v", rebuilt)
	}
	if rebuilt.LastMessageID == "" || !slices.Equal(rebuilt.Scope.AllowedActions, mainNode.Scope.AllowedActions) {
		t.Fatalf("rebuilt segment lost message/scope metadata: %+v", rebuilt)
	}

	// Finding #6 regression: bucketBranches ref must be restored and keySeqSegment must advance past seg-0001.
	rebuiltMainBr, hasMainBr, err := st2.GetBranch("main")
	if err != nil || !hasMainBr || rebuiltMainBr.HeadSegmentID != mainNode.SegmentID {
		t.Fatalf("expected main branch ref restored to %q, got has=%v br=%+v err=%v", mainNode.SegmentID, hasMainBr, rebuiltMainBr, err)
	}
	nextFork, _, err := st2.CreateForkSegment(model.SegmentNode{
		Ref:  "task/after-rebuild",
		Role: model.SegmentRoleTask,
	}, "main", false)
	if err != nil {
		t.Fatalf("CreateForkSegment after rebuild: %v", err)
	}
	if nextFork.SegmentID == mainNode.SegmentID {
		t.Fatalf("new segment after rebuild collided with restored %q!", mainNode.SegmentID)
	}
}

func TestBranchOwnerSpanTrailingNewlines(t *testing.T) {
	docs, err := NewSegmentDocStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	node := model.SegmentNode{SegmentID: "seg-newlines", Ref: "branch/a", CreatedAt: time.Now()}
	var msgs []model.HistoryMessage
	for _, text := range []string{"ok\n", "到了\n\n", "final\n"} {
		m, err := docs.AppendSegmentMessage(node, model.HistoryMessage{Speaker: model.SpeakerMaster, Text: text, OwnerSpan: &model.OwnerSpan{End: len(text)}})
		if err != nil {
			t.Fatal(err)
		}
		msgs = append(msgs, m)
	}
	for _, m := range msgs {
		got, found, err := docs.GetMessageByID(m.ID)
		if err != nil || !found || got.Text != m.Text || got.OwnerWords() != m.Text {
			t.Fatalf("want %q, got %q / %q %v", m.Text, got.Text, got.OwnerWords(), err)
		}
	}
}
