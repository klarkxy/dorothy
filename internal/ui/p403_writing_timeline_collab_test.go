package ui

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func newP403TestSession(t *testing.T) (*CollabValidationSession, *FakeWebViewBackend, ViewSnapshotProjection) {
	t.Helper()
	fakeWV := NewFakeWebViewBackend()
	sidebar := NewSidebarManager(fakeWV)
	t.Cleanup(sidebar.CloseAll)

	session, err := NewCollabValidationSession(CollabValidationSessionOptions{
		Sidebar: sidebar,
		Timeout: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewCollabValidationSession: %v", err)
	}
	snap := sampleSnapshot()
	proj := BuildSanitizedViewSnapshot(snap.Config, snap.Status, snap.Reminders, snap.Tasks, false, time.Now())
	return session, fakeWV, proj
}

// TestP403_V403_ChitchatIdleAndContinuousEditingZeroCapture verifies V4-03:
// chitchat, background notifications/reminders, continuous writing/timeline edits,
// zoom in/out, local undo, and focus shifts cause ZERO page captures, ZERO WebView
// probes, ZERO App Context queries, and ZERO spurious model turns.
func TestP403_V403_ChitchatIdleAndContinuousEditingZeroCapture(t *testing.T) {
	session, _, proj := newP403TestSession(t)

	writing, _, err := MountWritingSamplePage(session.Sidebar(), session.TSBridge(), proj, WritingSampleOptions{
		Mode:               CollabModeWritable,
		WriteCapability:    WriteCapScopedRevisionPatch,
		EnableAppContext:   true,
		AuthorizedForWrite: true,
	})
	if err != nil {
		t.Fatalf("MountWritingSamplePage: %v", err)
	}
	session.AttachWriting(writing)

	timeline, _, err := MountTimelineSamplePage(session.Sidebar(), session.TSBridge(), proj, TimelineSampleOptions{
		Mode:               CollabModeSampleOnly,
		EnableAppContext:   true,
		EnableTimecodeTool: true,
	})
	if err != nil {
		t.Fatalf("MountTimelineSamplePage: %v", err)
	}
	session.AttachTimeline(timeline, true)

	// 1. Continuous local editing, selection, caret moves, zoom, and undo on writing page.
	if _, err := session.Sidebar().SwitchApp(writing.AppID(), proj, false); err != nil {
		t.Fatalf("SwitchApp writing: %v", err)
	}
	for i := 0; i < 15; i++ {
		if _, err := writing.EditParagraph("doc:essay-a", "para-2", "持续写作本地草稿内容版本"); err != nil {
			t.Fatalf("EditParagraph #%d: %v", i, err)
		}
		if _, err := writing.PlaceCaret("para-2", 4); err != nil {
			t.Fatalf("PlaceCaret #%d: %v", i, err)
		}
		if _, err := writing.SelectParagraphRange("para-2", 0, 8); err != nil {
			t.Fatalf("SelectParagraphRange #%d: %v", i, err)
		}
	}
	writing.SetZoom(1.5)
	writing.SetZoom(0.8)
	writing.SetZoom(1.0)
	if _, _, _, _, ok := writing.Undo(); !ok {
		t.Fatalf("expected writing Undo to succeed")
	}
	writing.FocusComposer()

	// 2. Continuous timeline scrubbing, clip selection, zoom, clip note editing, and undo.
	if _, err := session.Sidebar().SwitchApp(timeline.AppID(), proj, false); err != nil {
		t.Fatalf("SwitchApp timeline: %v", err)
	}
	for i := int64(0); i < 10; i++ {
		timeline.ScrubPlayhead(i * 2500)
	}
	if _, err := timeline.SelectClip("clip-03", 19500); err != nil {
		t.Fatalf("SelectClip: %v", err)
	}
	timeline.SetZoom(1.75)
	timeline.SetZoom(1.0)
	if _, err := timeline.EditClipNote("clip-03", "本地调整叠化时长"); err != nil {
		t.Fatalf("EditClipNote: %v", err)
	}
	if _, _, _, ok := timeline.Undo(); !ok {
		t.Fatalf("expected timeline Undo to succeed")
	}
	timeline.FocusComposer()

	// 3. Background reminders, task completion events, and idle ticks must NOT touch active pages or wake model.
	for idx, src := range []MessageTriggerSource{TriggerBackgroundEvent, TriggerReminder, TriggerIdle} {
		bound, err := session.HandleBackgroundEvent(context.Background(), "bg-"+string(src), src)
		if err != nil {
			t.Fatalf("HandleBackgroundEvent(%s #%d): %v", src, idx, err)
		}
		if bound {
			t.Fatalf("background event %s unexpectedly bound active view", src)
		}
	}

	// 4. Ordinary unrelated chitchat must NOT capture, probe, or read either page.
	for i, msg := range []string{"今天天气真不错，随便聊两句", "Go 的 context.WithTimeout 怎么用？"} {
		bound, err := session.HandleChitchat(context.Background(), "chat-"+string(rune('1'+i)), msg)
		if err != nil {
			t.Fatalf("HandleChitchat(%q): %v", msg, err)
		}
		if bound {
			t.Fatalf("ordinary chitchat %q unexpectedly bound active view", msg)
		}
	}

	tel := session.Telemetry()
	if tel.TotalContentReadBytes != 0 {
		t.Fatalf("expected 0 content bytes read during edit/idle/chitchat, got %d", tel.TotalContentReadBytes)
	}
	if tel.UniversalFocusReads != 0 || tel.UniversalSnapshotReads != 0 {
		t.Fatalf("expected 0 universal reads, got focus=%d snapshot=%d", tel.UniversalFocusReads, tel.UniversalSnapshotReads)
	}
	if tel.AppContextSummaryQueries != 0 || tel.AppContextSelectionQueries != 0 || tel.TimecodeToolQueries != 0 {
		t.Fatalf("expected 0 App Context & timecode tool queries, got %+v", tel)
	}
	if tel.ScreenshotCount != 0 || tel.RawWebViewCaptureCalls != 0 || tel.ScreenshotBytes != 0 {
		t.Fatalf("expected 0 screenshots/captures, got %+v", tel)
	}
	if tel.LocalEditEventsReported != 0 || tel.BackgroundPolls != 0 {
		t.Fatalf("expected 0 local edit reports & 0 background polls, got %+v", tel)
	}
	if tel.BackgroundSkipped != 3 || tel.UnrelatedSkipped != 2 {
		t.Fatalf("expected 3 background skipped and 2 unrelated chitchat skipped, got bg=%d unrelated=%d", tel.BackgroundSkipped, tel.UnrelatedSkipped)
	}
	if tel.ModelTurns != 2 {
		t.Fatalf("expected strictly 2 model turns (from the 2 chitchat messages only), got %d", tel.ModelTurns)
	}
	if evals := len(writing.WebView().EvalHistory()); evals != 0 {
		t.Fatalf("expected 0 Eval probes on writing WebView, got %d", evals)
	}
	if evals := len(timeline.WebView().EvalHistory()); evals != 0 {
		t.Fatalf("expected 0 Eval probes on timeline WebView, got %d", evals)
	}
	wProv, wWrite, wEdits, wUndos, wZooms := writing.Stats()
	if wProv != 0 || wWrite != 0 || wEdits != 15 || wUndos != 1 || wZooms != 3 {
		t.Fatalf("unexpected writing stats: prov=%d write=%d edits=%d undos=%d zooms=%d", wProv, wWrite, wEdits, wUndos, wZooms)
	}
	tProv, tTool, tWrite, _, tUndos, tZooms := timeline.Stats()
	if tProv != 0 || tTool != 0 || tWrite != 0 || tUndos != 1 || tZooms != 2 {
		t.Fatalf("unexpected timeline stats: prov=%d tool=%d write=%d undos=%d zooms=%d", tProv, tTool, tWrite, tUndos, tZooms)
	}
}

// TestP403_V403_WritingUniversalObservationFirstZeroScreenshot verifies that an
// ordinary local static writing HTML page (read-only, NO App Context) answers
// selection and caret requests strictly via generic WebView observation with
// ZERO App Context calls, ZERO screenshots, D41 untrusted fencing, and zero mutations.
func TestP403_V403_WritingUniversalObservationFirstZeroScreenshot(t *testing.T) {
	session, _, proj := newP403TestSession(t)

	writing, snap, err := MountWritingSamplePage(session.Sidebar(), session.TSBridge(), proj, WritingSampleOptions{
		Mode:               CollabModeReadOnly,
		WriteCapability:    WriteCapNone,
		EnableAppContext:   false,
		AuthorizedForWrite: false,
	})
	if err != nil {
		t.Fatalf("MountWritingSamplePage: %v", err)
	}
	session.AttachWriting(writing)

	if snap.Trust != AppTrustExternal || !snap.ReadOnly {
		t.Fatalf("expected external read-only writing sample, got %+v", snap)
	}
	if htmlDoc := writing.WebView().HTML(); !strings.Contains(htmlDoc, `data-surface="writing-sample"`) || !strings.Contains(htmlDoc, `data-full-editor="false"`) {
		t.Fatalf("expected static writing sample HTML marker, got: %s", htmlDoc)
	}

	// 1. Highlight paragraph 2 and focus composer -> generic WebView observation answers with 0 screenshots & 0 App Context.
	origPara2, origRev, _ := writing.ParagraphText("doc:essay-a", "para-2")
	if _, err := writing.SelectParagraphRange("para-2", 0, 0); err != nil {
		t.Fatalf("SelectParagraphRange: %v", err)
	}
	if _, preserved := writing.FocusComposer(); !preserved {
		t.Fatalf("expected composer blur to preserve selection reference")
	}

	res, err := session.RunWritingCollabTurn(context.Background(), WritingCollabTurnRequest{
		RequestID:        "req-p403-ro-range",
		MessageText:      "把这一段精简成一句话",
		RequestWriteBack: false,
		ProposeFn: func(string) string {
			return "第二段：开发期用本样例验证选区建议与版本冲突保护。"
		},
	})
	if err != nil {
		t.Fatalf("RunWritingCollabTurn range: %v", err)
	}
	if res.ReadMode != "universal_observe" {
		t.Fatalf("expected universal_observe mode for ordinary text page, got %q", res.ReadMode)
	}
	if res.AppContextDelta != 0 {
		t.Fatalf("expected 0 App Context calls when generic observation suffices, got %d", res.AppContextDelta)
	}
	if res.ScreenshotsDelta != 0 {
		t.Fatalf("expected 0 screenshots when selection suffices (V4-03), got %d", res.ScreenshotsDelta)
	}
	if res.ContentReadBytes <= 0 || res.OriginalText != origPara2 {
		t.Fatalf("unexpected read content: bytes=%d text=%q", res.ContentReadBytes, res.OriginalText)
	}
	if !strings.Contains(res.Excerpt.FencedForModel, `trust="untrusted"`) {
		t.Fatalf("expected D41 untrusted fence on page content, got: %s", res.Excerpt.FencedForModel)
	}
	if res.ApplyResult.Status != CollabStatusSuggestionOnly || !res.ApplyResult.DraftPreserved {
		t.Fatalf("expected suggestion_only with draft preserved, got %+v", res.ApplyResult)
	}
	if !strings.Contains(res.OriginalDiff, "--- 原文选区") || !strings.Contains(res.OriginalDiff, "-"+origPara2) || !strings.Contains(res.OriginalDiff, "+第二段：开发期用本样例验证选区建议与版本冲突保护。") {
		t.Fatalf("expected unified diff against original text, got:\n%s", res.OriginalDiff)
	}

	// 2. Even if caller requests write-back on a read-only static HTML page, it degrades cleanly to suggestion_only without mutating the page.
	roWriteRes, err := session.RunWritingCollabTurn(context.Background(), WritingCollabTurnRequest{
		RequestID:        "req-p403-ro-write-attempt",
		MessageText:      "直接帮我改写这里",
		RequestWriteBack: true,
		Target:           writing,
		ProposeFn: func(string) string {
			return "第二段：只读建议文本（不可直接写入）。"
		},
	})
	if err != nil {
		t.Fatalf("RunWritingCollabTurn ro-write: %v", err)
	}
	if roWriteRes.ApplyResult.Status != CollabStatusSuggestionOnly || !roWriteRes.ApplyResult.DraftPreserved {
		t.Fatalf("expected read-only target to return suggestion_only, got %+v", roWriteRes.ApplyResult)
	}
	afterText, afterRev, _ := writing.ParagraphText("doc:essay-a", "para-2")
	if afterText != origPara2 || afterRev != origRev {
		t.Fatalf("read-only writing page was mutated: text=%q rev=%s", afterText, afterRev)
	}

	// 3. Collapsed caret (no range selection) reads bounded surrounding context with 0 screenshots & 0 App Context.
	if _, err := writing.PlaceCaret("para-1", 6); err != nil {
		t.Fatalf("PlaceCaret: %v", err)
	}
	writing.FocusComposer()
	caretRes, err := session.RunWritingCollabTurn(context.Background(), WritingCollabTurnRequest{
		RequestID:        "req-p403-ro-caret",
		MessageText:      "光标这里怎么衔接更自然？",
		RequestWriteBack: false,
	})
	if err != nil {
		t.Fatalf("RunWritingCollabTurn caret: %v", err)
	}
	if caretRes.ReadMode != "universal_observe" || caretRes.ScreenshotsDelta != 0 || caretRes.AppContextDelta != 0 {
		t.Fatalf("expected universal observation with 0 screenshots & 0 App Context for caret, got %+v", caretRes)
	}
	if !strings.Contains(caretRes.OriginalText, "第一段：协作") || !strings.Contains(caretRes.OriginalText, "工作台把对话") {
		t.Fatalf("expected bounded surrounding text around caret split, got %q", caretRes.OriginalText)
	}

	// 4. Sensitive password field is strictly blocked from observation (0 secret leakage, 0 screenshots).
	if _, err := writing.FocusSensitivePasswordField(); err != nil {
		t.Fatalf("FocusSensitivePasswordField: %v", err)
	}
	writing.FocusComposer()
	if _, err := session.RunWritingCollabTurn(context.Background(), WritingCollabTurnRequest{
		RequestID:   "req-p403-sensitive",
		MessageText: "帮我看看这里填的对不对",
	}); !errors.Is(err, ErrObserveSensitiveBlocked) {
		t.Fatalf("expected ErrObserveSensitiveBlocked for password field, got %v", err)
	}

	tel := session.Telemetry()
	if tel.ScreenshotCount != 0 || tel.RawWebViewCaptureCalls != 0 {
		t.Fatalf("expected 0 screenshots across entire ordinary-text workflow, got %+v", tel)
	}
	if tel.UniversalContentReadBytes <= 0 || tel.AppContextContentReadBytes != 0 {
		t.Fatalf("expected universal read bytes > 0 and App Context bytes == 0, got %+v", tel)
	}
}

// TestP403_V403_WritingOwnerEditsAfterSendConflictAndManagedWriteback verifies:
//   - Managed write-back succeeds ONLY when target, version, and authorization all match.
//   - Owner continuing to edit after send produces suggestion + diff against original/current text
//     and preserves the owner's live draft on conflict, supporting explicit rebase/reapply.
//   - Missing authorization, target drift, whole-file-overwrite-only, and removed anchor all fail safely.
func TestP403_V403_WritingOwnerEditsAfterSendConflictAndManagedWriteback(t *testing.T) {
	session, _, proj := newP403TestSession(t)

	writing, _, err := MountWritingSamplePage(session.Sidebar(), session.TSBridge(), proj, WritingSampleOptions{
		Mode:                       CollabModeWritable,
		WriteCapability:            WriteCapScopedRevisionPatch,
		EnableAppContext:           true,
		AuthorizedForWrite:         true,
		ServeHistoricalRevSnapshot: false,
	})
	if err != nil {
		t.Fatalf("MountWritingSamplePage: %v", err)
	}
	session.AttachWriting(writing)

	if _, err := writing.SelectParagraphRange("para-2", 0, 0); err != nil {
		t.Fatalf("SelectParagraphRange: %v", err)
	}
	writing.FocusComposer()

	// 1. Target, version (15), and authorization all match -> applied_to_draft (Saved=false, rev=16).
	draftRes, err := session.RunWritingCollabTurn(context.Background(), WritingCollabTurnRequest{
		RequestID:        "req-p403-write-draft",
		MessageText:      "帮我把这一段改简短并写入草稿",
		RequestWriteBack: true,
		PersistSave:      false,
		Target:           writing,
		ProposeFn: func(string) string {
			return "第二段：精简后的受管草稿文本。"
		},
	})
	if err != nil {
		t.Fatalf("RunWritingCollabTurn draft: %v", err)
	}
	if draftRes.ScreenshotsDelta != 0 {
		t.Fatalf("expected 0 screenshots for writing write-back, got %d", draftRes.ScreenshotsDelta)
	}
	if draftRes.ApplyResult.Status != CollabStatusAppliedToDraft || draftRes.ApplyResult.Saved || draftRes.ApplyResult.NewRevision != "16" {
		t.Fatalf("expected CollabStatusAppliedToDraft rev 16 (saved=false), got %+v", draftRes.ApplyResult)
	}
	txt, rev, dirty := writing.ParagraphText("doc:essay-a", "para-2")
	if txt != "第二段：精简后的受管草稿文本。" || rev != "16" || !dirty {
		t.Fatalf("unexpected doc state after draft patch: text=%q rev=%s dirty=%v", txt, rev, dirty)
	}
	// Unrelated doc:essay-b must remain untouched.
	txtB, revB, _ := writing.ParagraphText("doc:essay-b", "para-1")
	if !strings.Contains(txtB, "文章 B") || revB != "4" {
		t.Fatalf("unrelated document B was modified: text=%q rev=%s", txtB, revB)
	}

	// 2. Explicit PersistSave=true -> CollabStatusSaved with explicit save receipt (rev=17, dirty=false).
	if _, err := writing.SelectParagraphRange("para-2", 0, 0); err != nil {
		t.Fatalf("SelectParagraphRange rev 16: %v", err)
	}
	writing.FocusComposer()
	saveRes, err := session.RunWritingCollabTurn(context.Background(), WritingCollabTurnRequest{
		RequestID:        "req-p403-write-save",
		MessageText:      "这里定稿并保存",
		RequestWriteBack: true,
		PersistSave:      true,
		Target:           writing,
		ProposeFn: func(string) string {
			return "第二段：已保存的定稿版本。"
		},
	})
	if err != nil {
		t.Fatalf("RunWritingCollabTurn save: %v", err)
	}
	if saveRes.ApplyResult.Status != CollabStatusSaved || !saveRes.ApplyResult.Saved || saveRes.ApplyResult.SavedRevision != "17" {
		t.Fatalf("expected CollabStatusSaved rev 17, got %+v", saveRes.ApplyResult)
	}
	_, _, dirtyAfterSave := writing.ParagraphText("doc:essay-a", "para-2")
	if dirtyAfterSave {
		t.Fatalf("expected dirty=false after explicit save receipt")
	}

	// 3. Owner continues editing AFTER send (while model is preparing proposal) -> conflict preserves owner draft + displays diffs!
	if _, err := writing.SelectParagraphRange("para-2", 0, 0); err != nil {
		t.Fatalf("SelectParagraphRange rev 17: %v", err)
	}
	writing.FocusComposer()

	ownerLiveDraft := "第二段：主人在发送后继续亲手改写的新草稿（绝不可被覆盖）。"
	conflictRes, err := session.RunWritingCollabTurn(context.Background(), WritingCollabTurnRequest{
		RequestID:           "req-p403-owner-edit-conflict",
		MessageText:         "帮我再润色一下这里",
		RequestWriteBack:    true,
		PersistSave:         false,
		Target:              writing,
		KeepFrozenAfterTurn: true, // keep frozen so owner can explicitly resolve conflict
		AfterReadBeforeApply: func() {
			_, _ = writing.EditParagraph("doc:essay-a", "para-2", "第二段：中间过渡草稿")
			_, _ = writing.EditParagraph("doc:essay-a", "para-2", ownerLiveDraft)
		},
		ProposeFn: func(string) string {
			return "第二段：基于 rev 17 原文生成的润色建议。"
		},
	})
	if err != nil {
		t.Fatalf("RunWritingCollabTurn conflict: %v", err)
	}
	defer session.AppContext().ReleaseRequest(conflictRes.RequestID)

	if conflictRes.ApplyResult.Status != CollabStatusConflict || conflictRes.ApplyResult.ConflictReason != ConflictRevisionMismatch || !conflictRes.ApplyResult.DraftPreserved {
		t.Fatalf("expected ConflictRevisionMismatch with DraftPreserved, got %+v", conflictRes.ApplyResult)
	}
	if conflictRes.ApplyResult.ExpectedRevision != "17" || conflictRes.ApplyResult.CurrentRevision != "19" {
		t.Fatalf("expected expected=17 current=19, got %+v", conflictRes.ApplyResult)
	}
	// Diff against original text AND diff against current live draft are both available!
	if !strings.Contains(conflictRes.OriginalDiff, "-第二段：已保存的定稿版本。") || !strings.Contains(conflictRes.OriginalDiff, "+第二段：基于 rev 17 原文生成的润色建议。") {
		t.Fatalf("expected OriginalDiff against rev 17 original text, got:\n%s", conflictRes.OriginalDiff)
	}
	if !strings.Contains(conflictRes.ApplyResult.UnifiedDiff, ownerLiveDraft) {
		t.Fatalf("expected conflict UnifiedDiff to show owner's current live draft, got:\n%s", conflictRes.ApplyResult.UnifiedDiff)
	}
	// Owner's live draft MUST be 100% preserved!
	curText, curRev, _ := writing.ParagraphText("doc:essay-a", "para-2")
	if curText != ownerLiveDraft || curRev != "19" {
		t.Fatalf("owner draft was overwritten on conflict: text=%q rev=%s", curText, curRev)
	}

	// Owner previews diff (no write), then explicitly rebases onto rev 19 -> succeeds cleanly (rev 20).
	previewRes, err := session.CollabEdit().ResolveConflict(context.Background(), CollabResolveRequest{
		ConflictID: conflictRes.ApplyResult.ConflictID,
		Action:     ResolutionPreviewDiff,
		Caller:     ContextCallerMainTurn,
	})
	if err != nil || previewRes.Status != CollabStatusConflict || !previewRes.DraftPreserved {
		t.Fatalf("ResolutionPreviewDiff failed: %+v err=%v", previewRes, err)
	}
	rebasedProposal := "第二段：融合主人现稿与精简建议的最终草稿。"
	rebaseRes, err := session.CollabEdit().ResolveConflict(context.Background(), CollabResolveRequest{
		ConflictID:      conflictRes.ApplyResult.ConflictID,
		Action:          ResolutionRebaseAndReapply,
		Caller:          ContextCallerMainTurn,
		RebasedRevision: "19",
		RebasedProposal: rebasedProposal,
		PersistSave:     false,
	})
	if err != nil {
		t.Fatalf("ResolutionRebaseAndReapply: %v", err)
	}
	if rebaseRes.Status != CollabStatusAppliedToDraft || rebaseRes.NewRevision != "20" {
		t.Fatalf("expected rebase applied_to_draft rev 20, got %+v", rebaseRes)
	}
	if afterRebase, _, _ := writing.ParagraphText("doc:essay-a", "para-2"); afterRebase != rebasedProposal {
		t.Fatalf("rebased draft not applied: %q", afterRebase)
	}

	// 4. Owner edits while queued BEFORE ReadFrozenSegment -> fails closed with ErrAppContextStale (no silent rev substitution).
	if _, err := writing.SelectParagraphRange("para-2", 0, 0); err != nil {
		t.Fatalf("SelectParagraphRange rev 20: %v", err)
	}
	writing.FocusComposer()
	_, err = session.RunWritingCollabTurn(context.Background(), WritingCollabTurnRequest{
		RequestID:        "req-p403-queued-stale",
		MessageText:      "改一下这段",
		RequestWriteBack: true,
		Target:           writing,
		AfterFreezeBeforeRead: func() {
			_, _ = writing.EditParagraph("doc:essay-a", "para-2", "第二段：排队期间主人又编辑了。")
		},
	})
	if !errors.Is(err, ErrAppContextStale) {
		t.Fatalf("expected ErrAppContextStale when owner edits before read without historical snapshot, got %v", err)
	}

	// 5. Missing authorization -> blocked (read-only App Context NEVER grants write permission!).
	if _, err := writing.SelectParagraphRange("para-2", 0, 0); err != nil {
		t.Fatalf("SelectParagraphRange rev 21: %v", err)
	}
	writing.FocusComposer()
	writing.SetAuthorizedForWrite(false)
	unauthRes, err := session.RunWritingCollabTurn(context.Background(), WritingCollabTurnRequest{
		RequestID:        "req-p403-unauth-write",
		MessageText:      "帮我写回这一段",
		RequestWriteBack: true,
		Target:           writing,
		ProposeFn:        func(string) string { return "越权写入内容" },
	})
	if err != nil {
		t.Fatalf("RunWritingCollabTurn unauth: %v", err)
	}
	if unauthRes.ApplyResult.Status != CollabStatusTargetInvalid || unauthRes.ApplyResult.ConflictReason != ConflictUnauthorized || !unauthRes.ApplyResult.DraftPreserved {
		t.Fatalf("expected ConflictUnauthorized with DraftPreserved, got %+v", unauthRes.ApplyResult)
	}
	writing.SetAuthorizedForWrite(true)

	// 6. Target drift (asserting wrong object) -> blocked with ConflictTargetDrift.
	driftRes, err := session.RunWritingCollabTurn(context.Background(), WritingCollabTurnRequest{
		RequestID:        "req-p403-target-drift",
		MessageText:      "写回这段",
		RequestWriteBack: true,
		Target:           writing,
		AssertObjectID:   "doc:essay-b",
		ProposeFn:        func(string) string { return "串写内容" },
	})
	if err != nil {
		t.Fatalf("RunWritingCollabTurn drift: %v", err)
	}
	if driftRes.ApplyResult.Status != CollabStatusTargetInvalid || driftRes.ApplyResult.ConflictReason != ConflictTargetDrift || !driftRes.ApplyResult.DraftPreserved {
		t.Fatalf("expected ConflictTargetDrift, got %+v", driftRes.ApplyResult)
	}

	// 7. Whole-file-overwrite-only capability -> refused fail-closed, preserving owner draft.
	writing.SetWriteCapability(WriteCapWholeFileOverwriteOnly)
	wholeFileRes, err := session.RunWritingCollabTurn(context.Background(), WritingCollabTurnRequest{
		RequestID:        "req-p403-whole-file",
		MessageText:      "帮我替换这里",
		RequestWriteBack: true,
		Target:           writing,
		ProposeFn:        func(string) string { return "整篇覆盖尝试" },
	})
	if err != nil {
		t.Fatalf("RunWritingCollabTurn whole-file: %v", err)
	}
	if wholeFileRes.ApplyResult.Status != CollabStatusConflict || wholeFileRes.ApplyResult.ConflictReason != ConflictWholeFileOnly || !wholeFileRes.ApplyResult.DraftPreserved {
		t.Fatalf("expected ConflictWholeFileOnly with DraftPreserved, got %+v", wholeFileRes.ApplyResult)
	}
	writing.SetWriteCapability(WriteCapScopedRevisionPatch)

	// 8. Historical-snapshot mode: owner edits while queued -> reads original rev 21 text, shows diff vs original, still conflicts on apply!
	writing.SetServeHistoricalRevSnapshot(true)
	if _, err := writing.SelectParagraphRange("para-2", 0, 0); err != nil {
		t.Fatalf("SelectParagraphRange hist: %v", err)
	}
	writing.FocusComposer()
	histOwnerText := "第二段：历史快照测试中主人的最新修改。"
	histRes, err := session.RunWritingCollabTurn(context.Background(), WritingCollabTurnRequest{
		RequestID:        "req-p403-hist-snapshot",
		MessageText:      "精简这段",
		RequestWriteBack: true,
		Target:           writing,
		AfterFreezeBeforeRead: func() {
			_, _ = writing.EditParagraph("doc:essay-a", "para-2", histOwnerText)
		},
		ProposeFn: func(orig string) string { return orig + "（精简）" },
	})
	if err != nil {
		t.Fatalf("RunWritingCollabTurn hist: %v", err)
	}
	if histRes.OriginalText != "第二段：排队期间主人又编辑了。" {
		t.Fatalf("expected original frozen rev 21 text, got %q", histRes.OriginalText)
	}
	if histRes.ApplyResult.Status != CollabStatusConflict || !histRes.ApplyResult.DraftPreserved {
		t.Fatalf("expected conflict preserving newer owner draft, got %+v", histRes.ApplyResult)
	}
	if cur, _, _ := writing.ParagraphText("doc:essay-a", "para-2"); cur != histOwnerText {
		t.Fatalf("owner draft overwritten in historical snapshot conflict: %q", cur)
	}
}

// TestP403_V403_TimelineAppContextClipLocateAndNoTimecodeGuessing verifies V4-03
// on the fixed Canvas video timeline sample:
// - Optional App Context locates clip ID, verified timecode, and limited adjacent clips with 0 screenshots.
// - Authorized Timecode Tool works without App Context (0 screenshots).
// - Missing reliable timecode NEVER guesses exact timecode, frame, motion, or audio (even with local Canvas screenshot).
// - Default sample-only timeline refuses mutation without claiming to be a full NLE editor.
func TestP403_V403_TimelineAppContextClipLocateAndNoTimecodeGuessing(t *testing.T) {
	// Subtest A: Optional App Context locates clip ID + verified timecode + limited adjacent clips (0 screenshots!).
	t.Run("AppContextClipAndNeighborsZeroScreenshot", func(t *testing.T) {
		session, _, proj := newP403TestSession(t)
		timeline, _, err := MountTimelineSamplePage(session.Sidebar(), session.TSBridge(), proj, TimelineSampleOptions{
			Mode:                CollabModeSampleOnly,
			EnableAppContext:    true,
			EnableTimecodeTool:  false,
			MotionAudioVerified: false,
		})
		if err != nil {
			t.Fatalf("MountTimelineSamplePage: %v", err)
		}
		session.AttachTimeline(timeline, false)
		if htmlDoc := timeline.WebView().HTML(); !strings.Contains(htmlDoc, `data-surface="video-timeline-sample"`) || !strings.Contains(htmlDoc, `id="timeline-canvas"`) {
			t.Fatalf("expected static Canvas timeline HTML fixture, got: %s", htmlDoc)
		}

		if _, err := timeline.SelectClip("clip-03", 19250); err != nil {
			t.Fatalf("SelectClip: %v", err)
		}
		timeline.FocusComposer()

		res, err := session.RunTimelineCollabTurn(context.Background(), TimelineCollabTurnRequest{
			RequestID:             "req-p403-tl-ac",
			MessageText:           "这里的转场片段和前后镜头衔接合理吗？",
			Agent:                 AgentCapabilities{SupportsVision: true, ModelName: "vision-test"},
			IncludeVisualPosition: false, // clip & timecode ref suffices -> 0 screenshots!
			ReadNeighborClips:     true,
			RequestWriteBack:      true, // verify sample-only refuses direct write-back!
			ProposedNote:          "改为 250ms 快速叠化",
			Target:                timeline,
		})
		if err != nil {
			t.Fatalf("RunTimelineCollabTurn: %v", err)
		}
		if !res.ExactTimecodeVerified || res.ObserveResult.Timecode == nil {
			t.Fatalf("expected verified timecode from App Context, got %+v", res)
		}
		if res.ObserveResult.Timecode.ClipID != "clip-03" || res.ObserveResult.Timecode.PlayheadMS != 19250 ||
			res.ObserveResult.Timecode.RangeStartMS != 18500 || res.ObserveResult.Timecode.RangeEndMS != 24000 ||
			res.ObserveResult.Timecode.FPS != "30" || res.ObserveResult.Timecode.Source != "app_context" {
			t.Fatalf("unexpected timecode info: %+v", res.ObserveResult.Timecode)
		}
		if res.MotionAudioVerified || !strings.Contains(res.LimitationNote, "未取得对应视频/音频片段") {
			t.Fatalf("expected honest motion/audio limitation note, got motion=%v note=%q", res.MotionAudioVerified, res.LimitationNote)
		}
		if res.NeighborSummary == nil || res.NeighborSummary.SelectedClip.ClipID != "clip-03" ||
			res.NeighborSummary.PrevClip == nil || res.NeighborSummary.PrevClip.ClipID != "clip-02" ||
			res.NeighborSummary.NextClip == nil || res.NeighborSummary.NextClip.ClipID != "clip-04" {
			t.Fatalf("expected limited adjacent clip refs (clip-02 <- clip-03 -> clip-04), got %+v", res.NeighborSummary)
		}
		if res.ScreenshotsDelta != 0 || res.ScreenshotTaken {
			t.Fatalf("expected 0 screenshots when clip/timecode selection suffices, got delta=%d", res.ScreenshotsDelta)
		}
		// Sample-only timeline MUST return suggestion_only and NOT mutate clip note!
		if res.ApplyResult == nil || res.ApplyResult.Status != CollabStatusSuggestionOnly || !res.ApplyResult.DraftPreserved {
			t.Fatalf("expected sample-only timeline write attempt to return suggestion_only, got %+v", res.ApplyResult)
		}
		if note, _ := timeline.ClipNote("clip-03"); note != "叠化转场 500ms" {
			t.Fatalf("sample-only timeline clip was unexpectedly mutated: %q", note)
		}
	})

	// Subtest B: Authorized read-only Timecode Tool without App Context (0 screenshots).
	t.Run("AuthorizedTimecodeToolWithoutAppContext", func(t *testing.T) {
		session, _, proj := newP403TestSession(t)
		timeline, _, err := MountTimelineSamplePage(session.Sidebar(), session.TSBridge(), proj, TimelineSampleOptions{
			Mode:               CollabModeReadOnly,
			EnableAppContext:   false,
			EnableTimecodeTool: true,
		})
		if err != nil {
			t.Fatalf("MountTimelineSamplePage: %v", err)
		}
		session.AttachTimeline(timeline, true)

		if _, err := timeline.SelectClip("clip-02", 11200); err != nil {
			t.Fatalf("SelectClip: %v", err)
		}
		timeline.FocusComposer()

		res, err := session.RunTimelineCollabTurn(context.Background(), TimelineCollabTurnRequest{
			RequestID:             "req-p403-tl-tool",
			MessageText:           "当前播放头在哪个片段？",
			Agent:                 AgentCapabilities{SupportsVision: false, ModelName: "text-only"},
			IncludeVisualPosition: false,
		})
		if err != nil {
			t.Fatalf("RunTimelineCollabTurn tool: %v", err)
		}
		if !res.ExactTimecodeVerified || res.ObserveResult.Timecode == nil ||
			res.ObserveResult.Timecode.Source != "tool" || res.ObserveResult.Timecode.ClipID != "clip-02" ||
			res.ObserveResult.Timecode.PlayheadMS != 11200 {
			t.Fatalf("expected verified timecode from authorized tool, got %+v", res.ObserveResult)
		}
		tel := session.Telemetry()
		if tel.TimecodeToolQueries != 1 || tel.AppContextSummaryQueries != 0 || tel.ScreenshotCount != 0 {
			t.Fatalf("expected 1 tool query, 0 App Context queries, 0 screenshots; got %+v", tel)
		}
	})

	// Subtest C: Missing reliable timecode NEVER guesses exact timecode/frame/motion/audio!
	t.Run("NoTimecodeNeverGuessesVisionAndNonVision", func(t *testing.T) {
		session, _, proj := newP403TestSession(t)
		timeline, _, err := MountTimelineSamplePage(session.Sidebar(), session.TSBridge(), proj, TimelineSampleOptions{
			Mode:               CollabModeSampleOnly,
			EnableAppContext:   false,
			EnableTimecodeTool: false,
		})
		if err != nil {
			t.Fatalf("MountTimelineSamplePage: %v", err)
		}
		session.AttachTimeline(timeline, false)
		if htmlDoc := timeline.WebView().HTML(); !strings.Contains(htmlDoc, `data-surface="video-timeline-sample"`) || !strings.Contains(htmlDoc, `id="timeline-canvas"`) {
			t.Fatalf("expected static Canvas timeline HTML fixture, got: %s", htmlDoc)
		}

		if _, err := timeline.SelectClip("clip-03", 19250); err != nil {
			t.Fatalf("SelectClip: %v", err)
		}
		timeline.FocusComposer()

		// Vision-capable agent gets targeted local Canvas crop strictly for visual layout — NEVER guesses exact timecode!
		visRes, err := session.RunTimelineCollabTurn(context.Background(), TimelineCollabTurnRequest{
			RequestID:             "req-p403-tl-vision-notc",
			MessageText:           "看看时间线画面这里布局怎样，精确到第几帧？",
			Agent:                 AgentCapabilities{SupportsVision: true, ModelName: "vision-test"},
			IncludeVisualPosition: true,
		})
		if err != nil {
			t.Fatalf("RunTimelineCollabTurn vision no-tc: %v", err)
		}
		if visRes.ExactTimecodeVerified || visRes.MotionAudioVerified || visRes.GuessedTimecode {
			t.Fatalf("MUST NOT claim or guess exact timecode/motion/audio without verified source: %+v", visRes)
		}
		if !visRes.VisualPositionOnly || !visRes.ScreenshotTaken || visRes.ScreenshotsDelta != 1 || visRes.ObserveResult.Timecode != nil {
			t.Fatalf("expected visual-position-only Canvas crop with nil timecode, got %+v", visRes)
		}
		if !strings.Contains(visRes.LimitationNote, "不能凭静态截图判断精确时间码") {
			t.Fatalf("expected honest no-timecode limitation note, got %q", visRes.LimitationNote)
		}

		// Non-vision agent takes 0 screenshots and still refuses to guess exact timecode!
		textRes, err := session.RunTimelineCollabTurn(context.Background(), TimelineCollabTurnRequest{
			RequestID:             "req-p403-tl-novision-notc",
			MessageText:           "这里精确时间码是多少？",
			Agent:                 AgentCapabilities{SupportsVision: false, ModelName: "text-only"},
			IncludeVisualPosition: true,
		})
		if err != nil {
			t.Fatalf("RunTimelineCollabTurn non-vision no-tc: %v", err)
		}
		if textRes.ScreenshotTaken || textRes.ScreenshotsDelta != 0 || textRes.ExactTimecodeVerified || textRes.GuessedTimecode {
			t.Fatalf("expected 0 screenshots and no guessed timecode for non-vision agent, got %+v", textRes)
		}
	})
}

// TestP403_V403_InteractionMatrixSelectionCaretFocusZoomUndoClose verifies the
// complete Step 3 interaction matrix across Writing and Video Timeline:
// selection, caret, focus switching, zoom in/out (+ HiDPI crop math), undo
// (monotonic revision + managed write-back undo), selection cancel/remove, and page close.
func TestP403_V403_InteractionMatrixSelectionCaretFocusZoomUndoClose(t *testing.T) {
	session, _, proj := newP403TestSession(t)

	writing, _, err := MountWritingSamplePage(session.Sidebar(), session.TSBridge(), proj, WritingSampleOptions{
		Mode:               CollabModeWritable,
		WriteCapability:    WriteCapScopedRevisionPatch,
		EnableAppContext:   true,
		AuthorizedForWrite: true,
		DevicePixelRatio:   2.0,
		InitialZoom:        1.0,
	})
	if err != nil {
		t.Fatalf("MountWritingSamplePage: %v", err)
	}
	session.AttachWriting(writing)

	timeline, _, err := MountTimelineSamplePage(session.Sidebar(), session.TSBridge(), proj, TimelineSampleOptions{
		Mode:               CollabModeSampleOnly,
		EnableAppContext:   false,
		EnableTimecodeTool: false,
		DevicePixelRatio:   2.0,
		InitialZoom:        1.0,
	})
	if err != nil {
		t.Fatalf("MountTimelineSamplePage: %v", err)
	}
	session.AttachTimeline(timeline, false)

	// --- 1. Focus switching (Writing -> Timeline -> Board -> doc B) never drifts a frozen request! ---
	if _, err := session.Sidebar().SwitchApp(writing.AppID(), proj, false); err != nil {
		t.Fatalf("SwitchApp writing: %v", err)
	}
	if _, err := writing.SelectParagraphRange("para-2", 0, 0); err != nil {
		t.Fatalf("SelectParagraphRange: %v", err)
	}
	writing.FocusComposer()

	frozenWriting, err := session.AppContext().FreezeTargetForRequest(context.Background(), FreezeTargetRequest{
		RequestID:        "req-p403-focus-switch",
		MessageText:      "帮我修改这一段",
		Source:           TriggerMasterMessage,
		Caller:           ContextCallerMainTurn,
		Need:             AppContextNeedBusinessRevision,
		AutoDetectDeixis: true,
	})
	if err != nil {
		t.Fatalf("FreezeTargetForRequest writing: %v", err)
	}

	// Switch active app to Timeline, then to Built-in Board, and switch in-page doc to doc:essay-b!
	if _, err := session.Sidebar().SwitchApp(timeline.AppID(), proj, false); err != nil {
		t.Fatalf("SwitchApp timeline: %v", err)
	}
	session.Sidebar().RegisterBuiltinSampleApps()
	if _, err := session.Sidebar().OpenApp(SampleAppBoardID, proj, false); err != nil {
		t.Fatalf("OpenBuiltinSample board: %v", err)
	}
	if err := writing.SwitchActiveDocument("doc:essay-b"); err != nil {
		t.Fatalf("SwitchActiveDocument: %v", err)
	}

	ex, err := session.AppContext().ReadFrozenSegment(context.Background(), frozenWriting.RequestID, ReadSegmentOptions{
		Caller:      ContextCallerMainTurn,
		NeedExcerpt: true,
	})
	if err != nil {
		t.Fatalf("ReadFrozenSegment after tab & doc switch: %v", err)
	}
	if ex.ObjectID != "doc:essay-a" || strings.Contains(ex.RawExcerpt, "文章 B") {
		t.Fatalf("frozen target drifted across focus switch: %+v", ex)
	}
	session.AppContext().ReleaseRequest(frozenWriting.RequestID)
	_ = writing.SwitchActiveDocument("doc:essay-a")

	// --- 2. Zoom in/out on both Writing & Timeline: 0 captures during zoom, accurate scaled Canvas crop on demand! ---
	beforeZoomTel := session.Telemetry()
	writing.SetZoom(1.5)
	writing.SetZoom(0.75)
	writing.SetZoom(1.25)
	timeline.SetZoom(1.5)
	timeline.SetZoom(0.75)
	timeline.SetZoom(1.25)
	afterZoomTel := session.Telemetry()
	if afterZoomTel.ScreenshotCount != beforeZoomTel.ScreenshotCount ||
		afterZoomTel.RawWebViewCaptureCalls != beforeZoomTel.RawWebViewCaptureCalls ||
		afterZoomTel.ModelTurns != beforeZoomTel.ModelTurns ||
		afterZoomTel.TotalContentReadBytes != beforeZoomTel.TotalContentReadBytes {
		t.Fatalf("zooming must trigger 0 captures/reads/model turns: before=%+v after=%+v", beforeZoomTel, afterZoomTel)
	}
	if writing.WebView().ZoomFactor() != 1.25 || timeline.WebView().ZoomFactor() != 1.25 {
		t.Fatalf("expected WebView ZoomFactor=1.25, got w=%.2f t=%.2f", writing.WebView().ZoomFactor(), timeline.WebView().ZoomFactor())
	}

	// Switch to Timeline and take on-demand Canvas crop at zoom=1.25, DPR=2.0 -> verify exact scaled dimensions!
	if _, err := session.Sidebar().SwitchApp(timeline.AppID(), proj, false); err != nil {
		t.Fatalf("SwitchApp timeline for zoom crop: %v", err)
	}
	if _, err := timeline.SelectClip("clip-03", 19250); err != nil {
		t.Fatalf("SelectClip zoom: %v", err)
	}
	timeline.FocusComposer()
	zoomShotRes, err := session.RunTimelineCollabTurn(context.Background(), TimelineCollabTurnRequest{
		RequestID:             "req-p403-zoom-crop",
		MessageText:           "缩放后看一下时间线画布布局",
		Agent:                 AgentCapabilities{SupportsVision: true, ModelName: "vision-test"},
		IncludeVisualPosition: true,
		KeepFrozenAfterTurn:   true,
	})
	if err != nil {
		t.Fatalf("RunTimelineCollabTurn zoom crop: %v", err)
	}
	if !zoomShotRes.ScreenshotTaken || zoomShotRes.ObserveResult.Screenshot == nil {
		t.Fatalf("expected on-demand Canvas crop screenshot")
	}
	shotRef := zoomShotRes.ObserveResult.Screenshot
	if _, _, err := session.Observer().LoadScreenshotPNG(shotRef.RefID); err != nil {
		t.Fatalf("expected live ephemeral screenshot before close: %v", err)
	}
	// At viewport 800x540, zoom=1.25, DPR=2.0 -> source PNG 2000x1350; element rect (20,320,760,180) + 8px padding
	// maps cleanly inside bounds and respects DefaultScreenshotMaxW (1280) downscale cap!
	if shotRef.Width <= 0 || shotRef.Width > DefaultScreenshotMaxW || shotRef.Height <= 0 || shotRef.Height > DefaultScreenshotMaxH {
		t.Fatalf("unexpected zoomed screenshot dimensions: %dx%d", shotRef.Width, shotRef.Height)
	}

	// --- 3. Undo: local edit + undo monotonically bumps revision (blocks stale patch), and managed patch undo restores pre-patch text! ---
	if _, err := session.Sidebar().SwitchApp(writing.AppID(), proj, false); err != nil {
		t.Fatalf("SwitchApp writing for undo: %v", err)
	}
	origBeforeUndo, revBeforeUndo, _ := writing.ParagraphText("doc:essay-a", "para-2")
	if _, err := writing.SelectParagraphRange("para-2", 0, 0); err != nil {
		t.Fatalf("SelectParagraphRange undo: %v", err)
	}
	writing.FocusComposer()

	// Freeze at rev 15; owner edits (15 -> 16) then undoes locally (16 -> 17, text restored, rev monotonic!).
	beforeUndoTel := session.Telemetry()
	staleUndoRes, err := session.RunWritingCollabTurn(context.Background(), WritingCollabTurnRequest{
		RequestID:        "req-p403-local-edit-undo",
		MessageText:      "改一下这里",
		RequestWriteBack: true,
		Target:           writing,
		AfterReadBeforeApply: func() {
			_, _ = writing.EditParagraph("doc:essay-a", "para-2", "临时打字内容")
			_, _, _, _, _ = writing.Undo()
		},
		ProposeFn: func(string) string { return "过期版本建议" },
	})
	if err != nil {
		t.Fatalf("RunWritingCollabTurn local-edit-undo: %v", err)
	}
	if staleUndoRes.ApplyResult.Status != CollabStatusConflict || staleUndoRes.ApplyResult.ConflictReason != ConflictRevisionMismatch {
		t.Fatalf("expected monotonic revision conflict after edit+undo (expected %s, current 17), got %+v", revBeforeUndo, staleUndoRes.ApplyResult)
	}
	if curTxt, curRev, _ := writing.ParagraphText("doc:essay-a", "para-2"); curTxt != origBeforeUndo || curRev != "17" {
		t.Fatalf("expected original text at monotonic rev 17 after local undo, got text=%q rev=%s", curTxt, curRev)
	}
	if afterUndoTel := session.Telemetry(); afterUndoTel.ScreenshotCount != beforeUndoTel.ScreenshotCount {
		t.Fatalf("undo workflow must trigger 0 screenshots")
	}

	// Apply a valid managed write-back at rev 17 -> rev 18, then owner undoes managed write-back -> restores origBeforeUndo at rev 19!
	if _, err := writing.SelectParagraphRange("para-2", 0, 0); err != nil {
		t.Fatalf("SelectParagraphRange rev 17: %v", err)
	}
	writing.FocusComposer()
	patchRes, err := session.RunWritingCollabTurn(context.Background(), WritingCollabTurnRequest{
		RequestID:        "req-p403-managed-then-undo",
		MessageText:      "把这段改成精简版",
		RequestWriteBack: true,
		Target:           writing,
		ProposeFn:        func(string) string { return "第二段：受管写回后的文本。" },
	})
	if err != nil || patchRes.ApplyResult.Status != CollabStatusAppliedToDraft || patchRes.ApplyResult.NewRevision != "18" {
		t.Fatalf("expected applied_to_draft rev 18, got %+v err=%v", patchRes, err)
	}
	telBeforeManagedUndo := session.Telemetry()
	_, _, restored, revAfterUndo, undoOK := writing.Undo()
	if !undoOK || restored != origBeforeUndo || revAfterUndo != "19" {
		t.Fatalf("undo of managed write-back failed: ok=%v text=%q rev=%s", undoOK, restored, revAfterUndo)
	}
	telAfterManagedUndo := session.Telemetry()
	if telAfterManagedUndo.ModelTurns != telBeforeManagedUndo.ModelTurns ||
		telAfterManagedUndo.ScreenshotCount != telBeforeManagedUndo.ScreenshotCount {
		t.Fatalf("undoing managed write-back must trigger 0 model turns & 0 captures")
	}

	// --- 4. Cancel / remove selection expires reference cleanly (cannot resurrect). ---
	if _, err := writing.SelectParagraphRange("para-1", 0, 5); err != nil {
		t.Fatalf("SelectParagraphRange cancel: %v", err)
	}
	writing.ClearSelection()
	if _, err := session.RunWritingCollabTurn(context.Background(), WritingCollabTurnRequest{
		RequestID:   "req-p403-after-cancel",
		MessageText: "改一下这里",
	}); !errors.Is(err, ErrObserveNoSelection) {
		t.Fatalf("expected ErrObserveNoSelection after ClearSelection, got %v", err)
	}

	// --- 5. Page close immediately invalidates frozen targets, revokes bridge providers, purges screenshots, with 0 model turns! ---
	if _, err := writing.SelectParagraphRange("para-2", 0, 0); err != nil {
		t.Fatalf("SelectParagraphRange before close: %v", err)
	}
	writing.FocusComposer()
	frozenBeforeClose, err := session.AppContext().FreezeTargetForRequest(context.Background(), FreezeTargetRequest{
		RequestID:        "req-p403-before-close",
		MessageText:      "改这里",
		Source:           TriggerMasterMessage,
		Caller:           ContextCallerMainTurn,
		Need:             AppContextNeedBusinessRevision,
		AutoDetectDeixis: true,
	})
	if err != nil {
		t.Fatalf("FreezeTargetForRequest before close: %v", err)
	}

	telBeforeClose := session.Telemetry()
	session.Sidebar().CloseApp(writing.AppID())
	session.Sidebar().CloseApp(timeline.AppID())
	telAfterClose := session.Telemetry()
	if telAfterClose.ModelTurns != telBeforeClose.ModelTurns || telAfterClose.ScreenshotCount != telBeforeClose.ScreenshotCount {
		t.Fatalf("closing pages must trigger 0 model turns & 0 captures")
	}
	if session.TSBridge().HasActiveContextProvider(writing.ViewID()) {
		t.Fatalf("expected writing context.provide handler disposed on page close")
	}
	if _, err := session.AppContext().ReadFrozenSegment(context.Background(), frozenBeforeClose.RequestID, ReadSegmentOptions{
		Caller:      ContextCallerMainTurn,
		NeedExcerpt: true,
	}); !errors.Is(err, ErrAppContextTargetInvalidated) {
		t.Fatalf("expected ErrAppContextTargetInvalidated on read after close, got %v", err)
	}
	closeApplyRes, err := session.CollabEdit().ApplyProposal(context.Background(), CollabApplyRequest{
		RequestID:       frozenBeforeClose.RequestID,
		Caller:          ContextCallerMainTurn,
		Target:          writing,
		OriginalExcerpt: origBeforeUndo,
		ProposedText:    "关闭后延迟写回",
	})
	if err != nil {
		t.Fatalf("ApplyProposal after close: %v", err)
	}
	if closeApplyRes.Status != CollabStatusTargetInvalid || closeApplyRes.ConflictReason != ConflictViewReloadedOrClosed || !closeApplyRes.DraftPreserved {
		t.Fatalf("expected ConflictViewReloadedOrClosed after page close, got %+v", closeApplyRes)
	}
	// Closing timeline page must immediately purge its ephemeral screenshot!
	if _, _, err := session.Observer().LoadScreenshotPNG(shotRef.RefID); !errors.Is(err, ErrObserveRefExpired) {
		t.Fatalf("expected ephemeral screenshot purged on timeline close, got %v", err)
	}
	if liveShots := session.Observer().Metrics().LiveEphemeralScreenshots; liveShots != 0 {
		t.Fatalf("expected 0 live ephemeral screenshots after closing pages, got %d", liveShots)
	}
}

// TestP403_V403_CapabilityBoundariesTelemetryAndD158Matrix verifies separate
// capability recording for writing vs video timeline (writable / readonly / sample_only),
// no full editor built (D152), telemetry accuracy, and D158 real-machine separation.
func TestP403_V403_CapabilityBoundariesTelemetryAndD158Matrix(t *testing.T) {
	session, _, proj := newP403TestSession(t)

	writing, _, err := MountWritingSamplePage(session.Sidebar(), session.TSBridge(), proj, WritingSampleOptions{
		Mode:               CollabModeWritable,
		WriteCapability:    WriteCapScopedRevisionPatch,
		EnableAppContext:   true,
		AuthorizedForWrite: true,
	})
	if err != nil {
		t.Fatalf("MountWritingSamplePage: %v", err)
	}
	session.AttachWriting(writing)

	timeline, _, err := MountTimelineSamplePage(session.Sidebar(), session.TSBridge(), proj, TimelineSampleOptions{
		Mode:               CollabModeSampleOnly,
		EnableAppContext:   true,
		EnableTimecodeTool: false,
	})
	if err != nil {
		t.Fatalf("MountTimelineSamplePage: %v", err)
	}
	session.AttachTimeline(timeline, false)

	// Separate capability boundary records: Writing is writable (scoped revision patch), Timeline is sample_only (WriteCapNone), neither builds a full editor!
	capMat := session.CapabilityMatrix()
	if capMat.FullEditorBuilt || capMat.Writing.FullEditorBuilt || capMat.Timeline.FullEditorBuilt {
		t.Fatalf("D152 violation: FullEditorBuilt must always be false: %+v", capMat)
	}
	if capMat.Writing.Surface != SurfaceWriting || capMat.Writing.Mode != CollabModeWritable ||
		capMat.Writing.WriteCapability != WriteCapScopedRevisionPatch || capMat.Writing.ObservationPrimary != "universal_webview" {
		t.Fatalf("unexpected writing capability record: %+v", capMat.Writing)
	}
	if capMat.Timeline.Surface != SurfaceVideoTimeline || capMat.Timeline.Mode != CollabModeSampleOnly ||
		capMat.Timeline.WriteCapability != WriteCapNone || capMat.Timeline.ObservationPrimary != "optional_app_context_or_timecode_tool" {
		t.Fatalf("unexpected timeline capability record: %+v", capMat.Timeline)
	}

	// Execute one universal writing turn + one timeline App Context turn and verify complete telemetry accounting.
	if _, err := session.Sidebar().SwitchApp(writing.AppID(), proj, false); err != nil {
		t.Fatalf("SwitchApp writing: %v", err)
	}
	if _, err := writing.SelectParagraphRange("para-1", 0, 0); err != nil {
		t.Fatalf("SelectParagraphRange: %v", err)
	}
	writing.FocusComposer()
	if _, err := session.RunWritingCollabTurn(context.Background(), WritingCollabTurnRequest{
		RequestID:        "req-p403-tel-w",
		MessageText:      "精简第一段",
		RequestWriteBack: false,
	}); err != nil {
		t.Fatalf("RunWritingCollabTurn: %v", err)
	}

	if _, err := session.Sidebar().SwitchApp(timeline.AppID(), proj, false); err != nil {
		t.Fatalf("SwitchApp timeline: %v", err)
	}
	if _, err := timeline.SelectClip("clip-03", 19250); err != nil {
		t.Fatalf("SelectClip: %v", err)
	}
	timeline.FocusComposer()
	if _, err := session.RunTimelineCollabTurn(context.Background(), TimelineCollabTurnRequest{
		RequestID:             "req-p403-tel-tl",
		MessageText:           "定位当前片段和相邻镜头",
		Agent:                 AgentCapabilities{SupportsVision: true},
		IncludeVisualPosition: false,
		ReadNeighborClips:     true,
	}); err != nil {
		t.Fatalf("RunTimelineCollabTurn: %v", err)
	}

	tel := session.Telemetry()
	if tel.UniversalContentReadBytes <= 0 || tel.AppContextContentReadBytes <= 0 ||
		tel.TotalContentReadBytes != tel.UniversalContentReadBytes+tel.AppContextContentReadBytes {
		t.Fatalf("unexpected content read telemetry: %+v", tel)
	}
	if tel.ScreenshotCount != 0 || tel.RawWebViewCaptureCalls != 0 {
		t.Fatalf("expected 0 screenshots for text-selection + App-Context clip turns, got %+v", tel)
	}
	if tel.ModelTurns != 2 || tel.LocalEditEventsReported != 0 || tel.BackgroundPolls != 0 {
		t.Fatalf("unexpected turn/polling telemetry: %+v", tel)
	}

	// Verify D158 verification matrix separates automated/simulated from pending real-machine items (`待实测`).
	d158 := BuildP403VerificationMatrix()
	if d158.FullEditorBuilt || len(d158.AutomatedChecks) < 5 || len(d158.RealMachineGaps) < 6 {
		t.Fatalf("unexpected D158 P4-03 verification matrix: %+v", d158)
	}
	for _, gap := range d158.RealMachineGaps {
		if gap.Status != "待实测" {
			t.Fatalf("expected all real-machine gaps marked 待实测 per D158, got %+v", gap)
		}
	}
}

// TestP403_V403_ConcurrentInteractionsAndTimelineScopedWriteGuard verifies
// thread-safety under concurrent local edits/zoom/telemetry and proves that an
// explicitly authorized timeline scoped-note write follows the exact same
// target + version + authorization + draft-preservation rules as writing.
func TestP403_V403_ConcurrentInteractionsAndTimelineScopedWriteGuard(t *testing.T) {
	session, _, proj := newP403TestSession(t)

	timeline, _, err := MountTimelineSamplePage(session.Sidebar(), session.TSBridge(), proj, TimelineSampleOptions{
		Mode:               CollabModeWritable,
		WriteCapability:    WriteCapScopedRevisionPatch,
		EnableAppContext:   true,
		AuthorizedForWrite: true,
	})
	if err != nil {
		t.Fatalf("MountTimelineSamplePage writable: %v", err)
	}
	session.AttachTimeline(timeline, false)

	if _, err := timeline.SelectClip("clip-03", 19250); err != nil {
		t.Fatalf("SelectClip: %v", err)
	}
	timeline.FocusComposer()

	// 1. Target, revision (3), and authorization all match -> scoped note patch applied to draft (rev 4), 0 screenshots.
	okRes, err := session.RunTimelineCollabTurn(context.Background(), TimelineCollabTurnRequest{
		RequestID:             "req-p403-tl-scoped-ok",
		MessageText:           "把当前片段的转场备注改为 250ms 叠化",
		Agent:                 AgentCapabilities{SupportsVision: true},
		IncludeVisualPosition: false,
		ReadNeighborClips:     true,
		RequestWriteBack:      true,
		ProposedNote:          "叠化转场 250ms",
		Target:                timeline,
	})
	if err != nil {
		t.Fatalf("RunTimelineCollabTurn scoped ok: %v", err)
	}
	if okRes.ApplyResult == nil || okRes.ApplyResult.Status != CollabStatusAppliedToDraft || okRes.ApplyResult.NewRevision != "4" || okRes.ScreenshotsDelta != 0 {
		t.Fatalf("expected applied_to_draft rev 4 with 0 screenshots, got %+v", okRes)
	}
	if note, rev := timeline.ClipNote("clip-03"); note != "叠化转场 250ms" || rev != "4" {
		t.Fatalf("unexpected clip note after scoped patch: note=%q rev=%s", note, rev)
	}

	// 2. Owner edits clip note after send -> revision conflict preserves owner's note!
	if _, err := timeline.SelectClip("clip-03", 19250); err != nil {
		t.Fatalf("SelectClip conflict: %v", err)
	}
	timeline.FocusComposer()
	conflictRes, err := session.RunTimelineCollabTurn(context.Background(), TimelineCollabTurnRequest{
		RequestID:             "req-p403-tl-scoped-conflict",
		MessageText:           "再改一下这个转场备注",
		Agent:                 AgentCapabilities{SupportsVision: false},
		IncludeVisualPosition: false,
		ReadNeighborClips:     false,
		RequestWriteBack:      true,
		ProposedNote:          "硬切",
		Target:                timeline,
		AfterFreezeBeforeObserve: func() {
			_, _ = timeline.EditClipNote("clip-03", "主人亲手改的 180ms 交叉叠化")
		},
	})
	if err != nil {
		t.Fatalf("RunTimelineCollabTurn scoped conflict: %v", err)
	}
	if conflictRes.ApplyResult == nil || conflictRes.ApplyResult.Status != CollabStatusConflict || !conflictRes.ApplyResult.DraftPreserved {
		t.Fatalf("expected conflict preserving owner's clip note, got %+v", conflictRes.ApplyResult)
	}
	if note, rev := timeline.ClipNote("clip-03"); note != "主人亲手改的 180ms 交叉叠化" || rev != "5" {
		t.Fatalf("owner's timeline note was overwritten: note=%q rev=%s", note, rev)
	}

	// 3. Concurrent scrubbing, zoom, chitchat, and telemetry queries stay race-free with 0 spurious captures.
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := int64(0); i < 20; i++ {
			timeline.ScrubPlayhead(i * 1000)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			timeline.SetZoom(1.0 + float64(i%3)*0.25)
			_ = session.Telemetry()
			_ = session.CapabilityMatrix()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			_, _ = session.HandleChitchat(context.Background(), "conc-chat", "普通闲聊不触碰时间线")
		}
	}()
	wg.Wait()

	tel := session.Telemetry()
	if tel.ScreenshotCount != 0 || tel.RawWebViewCaptureCalls != 0 || tel.LocalEditEventsReported != 0 || tel.BackgroundPolls != 0 {
		t.Fatalf("unexpected captures or polling during concurrent operations: %+v", tel)
	}
}

// TestP403_V403_FrozenTargetNoLiveFallbackAndAnchorInvalidation verifies all
// fail-closed anti-drift guarantees:
//  1. Scrubbing playhead or switching clip after FreezeTargetForRequest NEVER drifts
//     to the newly selected clip/playhead on ReadFrozenSegment or ObserveTimeline.
//  2. TimecodeTool fails closed on un-refocused scrub drift or view/origin/object mismatch.
//  3. Missing/malformed frozen anchors or selections fail closed (never falling back to live state).
//  4. WritingSamplePage.InvalidateAnchor fails closed on both ReadFrozenSegment and ApplyProposal.
func TestP403_V403_FrozenTargetNoLiveFallbackAndAnchorInvalidation(t *testing.T) {
	session, _, proj := newP403TestSession(t)

	writing, _, err := MountWritingSamplePage(session.Sidebar(), session.TSBridge(), proj, WritingSampleOptions{
		Mode:               CollabModeWritable,
		WriteCapability:    WriteCapScopedRevisionPatch,
		EnableAppContext:   true,
		AuthorizedForWrite: true,
	})
	if err != nil {
		t.Fatalf("MountWritingSamplePage: %v", err)
	}
	session.AttachWriting(writing)

	timeline, _, err := MountTimelineSamplePage(session.Sidebar(), session.TSBridge(), proj, TimelineSampleOptions{
		Mode:               CollabModeWritable,
		WriteCapability:    WriteCapScopedRevisionPatch,
		EnableAppContext:   true,
		EnableTimecodeTool: true,
		AuthorizedForWrite: true,
	})
	if err != nil {
		t.Fatalf("MountTimelineSamplePage: %v", err)
	}
	session.AttachTimeline(timeline, true)

	// 1. Timeline scrub + clip switch AFTER FreezeTargetForRequest must preserve frozen clip-03 @ 19250ms (zero drift!).
	if _, err := session.Sidebar().SwitchApp(timeline.AppID(), proj, false); err != nil {
		t.Fatalf("SwitchApp timeline: %v", err)
	}
	if _, err := timeline.SelectClip("clip-03", 19250); err != nil {
		t.Fatalf("SelectClip clip-03: %v", err)
	}
	timeline.FocusComposer()

	tlRes, err := session.RunTimelineCollabTurn(context.Background(), TimelineCollabTurnRequest{
		RequestID:             "req-p403-tl-no-scrub-drift",
		MessageText:           "看看这个片段和前后镜头",
		Agent:                 AgentCapabilities{SupportsVision: false},
		IncludeVisualPosition: false,
		ReadNeighborClips:     true,
		AfterFreezeBeforeObserve: func() {
			// Scrub and switch live selection to clip-01 AFTER freeze!
			timeline.ScrubPlayhead(1500)
			_, _ = timeline.SelectClip("clip-01", 1500)
		},
	})
	if err != nil {
		t.Fatalf("RunTimelineCollabTurn no-scrub-drift: %v", err)
	}
	if !tlRes.ExactTimecodeVerified || tlRes.ObserveResult.Timecode == nil ||
		tlRes.ObserveResult.Timecode.ClipID != "clip-03" || tlRes.ObserveResult.Timecode.PlayheadMS != 19250 {
		t.Fatalf("frozen timeline timecode drifted after scrub/clip switch: %+v", tlRes.ObserveResult)
	}
	if tlRes.NeighborSummary == nil || tlRes.NeighborSummary.SelectedClip.ClipID != "clip-03" ||
		tlRes.NeighborSummary.PlayheadMS != 19250 ||
		tlRes.NeighborSummary.PrevClip == nil || tlRes.NeighborSummary.PrevClip.ClipID != "clip-02" ||
		tlRes.NeighborSummary.NextClip == nil || tlRes.NeighborSummary.NextClip.ClipID != "clip-04" {
		t.Fatalf("frozen timeline neighbor summary drifted after scrub/clip switch: %+v", tlRes.NeighborSummary)
	}

	// 2. TimecodeTool fails closed on scrub drift and mismatched view/origin/object.
	if _, err := timeline.SelectClip("clip-02", 11200); err != nil {
		t.Fatalf("SelectClip clip-02: %v", err)
	}
	toolFn := timeline.TimecodeTool()
	if _, err := toolFn(context.Background(), TimecodeQueryRequest{
		ViewID:   "wrong-view",
		Origin:   timeline.Origin(),
		ObjectID: timeline.ProjectID(),
	}); !errors.Is(err, ErrViewChannelRevoked) {
		t.Fatalf("expected ErrViewChannelRevoked for wrong viewID, got %v", err)
	}
	if _, err := toolFn(context.Background(), TimecodeQueryRequest{
		ViewID:   timeline.ViewID(),
		Origin:   "https://evil.example",
		ObjectID: timeline.ProjectID(),
	}); !errors.Is(err, ErrViewOriginMismatch) {
		t.Fatalf("expected ErrViewOriginMismatch for wrong origin, got %v", err)
	}
	// Scrubbing playhead without re-pinning selection must cause TimecodeTool to fail closed!
	timeline.ScrubPlayhead(25000)
	if _, err := toolFn(context.Background(), TimecodeQueryRequest{
		ViewID:   timeline.ViewID(),
		Origin:   timeline.Origin(),
		ObjectID: timeline.ProjectID(),
	}); !errors.Is(err, ErrTimelineTimecodeUnavailable) {
		t.Fatalf("expected ErrTimelineTimecodeUnavailable on un-refocused scrub drift, got %v", err)
	}

	// 3. Empty/malformed frozen anchors and selections fail closed (zero live-state fallback).
	if resp, err := writing.handleContextQuery(context.Background(), ContextQueryRequest{
		Kind:      ContextQuerySelection,
		Object:    "doc:essay-a",
		Revision:  "15",
		Selection: "",
	}); err != nil || resp.Status != "stale" {
		t.Fatalf("expected writing ContextQuerySelection with empty Selection to fail closed with stale, got %+v err=%v", resp, err)
	}
	if resp, err := writing.handleContextQuery(context.Background(), ContextQueryRequest{
		Kind:      ContextQuerySelection,
		Object:    "",
		Revision:  "15",
		Selection: "para-2",
	}); err != nil || resp.Status != "stale" {
		t.Fatalf("expected writing ContextQuerySelection with empty Object to fail closed with stale, got %+v err=%v", resp, err)
	}
	if rec, err := writing.ApplyScopedPatch(context.Background(), CollabPatchRequest{
		ViewID:           writing.ViewID(),
		NavEpoch:         writing.navEpoch,
		Origin:           writing.Origin(),
		ObjectID:         "doc:essay-a",
		ExpectedRevision: "15",
		AnchorID:         "",
		ProposedText:     "不应回退到实时选区",
	}); err != nil || rec.Applied || rec.ConflictReason != ConflictAnchorInvalidated {
		t.Fatalf("expected writing ApplyScopedPatch with empty AnchorID to fail closed with ConflictAnchorInvalidated, got %+v err=%v", rec, err)
	}

	for _, badSel := range []string{"", "not-a-clip", `{"playhead_ms":1000}`} {
		if resp, err := timeline.handleContextQuery(context.Background(), ContextQueryRequest{
			Kind:      ContextQuerySelection,
			Object:    timeline.ProjectID(),
			Revision:  "3",
			Selection: badSel,
		}); err != nil || resp.Status != "stale" {
			t.Fatalf("expected timeline ContextQuerySelection(%q) to fail closed with stale, got %+v err=%v", badSel, resp, err)
		}
		if rec, err := timeline.ApplyScopedPatch(context.Background(), CollabPatchRequest{
			ViewID:           timeline.ViewID(),
			NavEpoch:         timeline.navEpoch,
			Origin:           timeline.Origin(),
			ObjectID:         timeline.ProjectID(),
			ExpectedRevision: "3",
			AnchorID:         badSel,
			ProposedText:     "不应回退到实时片段",
		}); err != nil || rec.Applied || rec.ConflictReason != ConflictAnchorInvalidated {
			t.Fatalf("expected timeline ApplyScopedPatch(%q) to fail closed with ConflictAnchorInvalidated, got %+v err=%v", badSel, rec, err)
		}
	}

	// 4. WritingSamplePage.InvalidateAnchor fails closed on both ApplyProposal and ReadFrozenSegment, preserving draft.
	if _, err := session.Sidebar().SwitchApp(writing.AppID(), proj, false); err != nil {
		t.Fatalf("SwitchApp writing: %v", err)
	}
	origText, origRev, _ := writing.ParagraphText("doc:essay-a", "para-2")
	if _, err := writing.SelectParagraphRange("para-2", 0, 0); err != nil {
		t.Fatalf("SelectParagraphRange: %v", err)
	}
	writing.FocusComposer()

	invApplyRes, err := session.RunWritingCollabTurn(context.Background(), WritingCollabTurnRequest{
		RequestID:           "req-p403-anchor-invalidated",
		MessageText:         "精简这一段",
		RequestWriteBack:    true,
		Target:              writing,
		KeepFrozenAfterTurn: true,
		AfterReadBeforeApply: func() {
			writing.InvalidateAnchor("doc:essay-a")
		},
		ProposeFn: func(string) string { return "节点已失效后的写入尝试" },
	})
	if err != nil {
		t.Fatalf("RunWritingCollabTurn anchor invalidated: %v", err)
	}
	defer session.AppContext().ReleaseRequest(invApplyRes.RequestID)

	if invApplyRes.ApplyResult.Status != CollabStatusConflict || invApplyRes.ApplyResult.ConflictReason != ConflictAnchorInvalidated || !invApplyRes.ApplyResult.DraftPreserved {
		t.Fatalf("expected ConflictAnchorInvalidated with DraftPreserved, got %+v", invApplyRes.ApplyResult)
	}
	if afterTxt, afterRev, _ := writing.ParagraphText("doc:essay-a", "para-2"); afterTxt != origText || afterRev != origRev {
		t.Fatalf("draft mutated after anchor invalidation: text=%q rev=%s", afterTxt, afterRev)
	}
	if _, err := session.AppContext().ReadFrozenSegment(context.Background(), invApplyRes.RequestID, ReadSegmentOptions{
		Caller:      ContextCallerMainTurn,
		NeedExcerpt: true,
	}); !errors.Is(err, ErrAppContextStale) {
		t.Fatalf("expected ErrAppContextStale reading frozen segment after anchor invalidation, got %v", err)
	}
}
