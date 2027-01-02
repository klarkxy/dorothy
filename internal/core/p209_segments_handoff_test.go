package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/persona"
	"dorothy/internal/storage"
)

// TestP209_V262_V263_RotationWatermarksMidnightCacheAndHardBudget verifies V2-62 & V2-63:
//   - Short segment crossing calendar midnight with warm/cold/unknown cache NEVER rotates.
//   - Idle expiration requires BOTH elapsed >= 120m AND tokens >= 16,000 (119m/16000 -> no, 120m/15999 -> no, 120m/16000 -> yes).
//   - 24 turns, soft watermark min(65%*window, MaxTokens), and pre-send hard budget overflow trigger rotation.
func TestP209_V262_V263_RotationWatermarksMidnightCacheAndHardBudget(t *testing.T) {
	cfg := model.DefaultConfig(t.TempDir())
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "claude-sonnet"
	cfg.Rotation.MaxTokens = 120000
	cfg.Rotation.MaxTurns = 24
	cfg.Rotation.IdleMinutes = 120
	cfg.Rotation.IdleMinTokens = 16000

	baseTime := time.Date(2026, 12, 18, 23, 55, 0, 0, time.UTC)
	afterMidnight := time.Date(2026, 12, 19, 0, 5, 0, 0, time.UTC)

	shortSeg := model.SegmentState{
		SegmentID:       "seg-0001",
		ACPSessionID:    "sess-1",
		Harness:         model.HarnessClaude,
		Model:           "claude-sonnet",
		TurnCount:       2,
		EstimatedTokens: 800,
		LastReplyAt:     baseTime,
	}

	// V2-62: Crossing midnight under warm, cold, and unknown cache states NEVER forces rotation!
	for _, cacheState := range []string{"warm", "cold", "unknown"} {
		dec := EvaluateSegmentRotation(RotationEvalInput{
			Seg:            shortSeg,
			Cfg:            cfg,
			Now:            afterMidnight,
			IncomingTokens: 50,
			ContextWindow:  200000,
			CacheState:     cacheState,
		})
		if dec.ShouldRotate {
			t.Fatalf("V2-62 violated: midnight crossing with cache=%q unexpectedly rotated: %+v", cacheState, dec)
		}
	}

	// V2-63a: Idle 119 min + 16,000 tokens -> NO rotate.
	idleBase := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	seg16k := shortSeg
	seg16k.LastReplyAt = idleBase
	seg16k.EstimatedTokens = 16000
	if dec := EvaluateSegmentRotation(RotationEvalInput{
		Seg: seg16k, Cfg: cfg, Now: idleBase.Add(119 * time.Minute),
	}); dec.ShouldRotate {
		t.Fatalf("V2-63: 119m + 16000 tokens must NOT rotate, got %+v", dec)
	}

	// V2-63b: Idle 120 min + 15,999 tokens -> NO rotate.
	seg15999 := shortSeg
	seg15999.LastReplyAt = idleBase
	seg15999.EstimatedTokens = 15999
	if dec := EvaluateSegmentRotation(RotationEvalInput{
		Seg: seg15999, Cfg: cfg, Now: idleBase.Add(120 * time.Minute),
	}); dec.ShouldRotate {
		t.Fatalf("V2-63: 120m + 15999 tokens must NOT rotate, got %+v", dec)
	}

	// V2-63c: Idle 120 min + 16,000 tokens -> YES rotate ("idle_expired").
	if dec := EvaluateSegmentRotation(RotationEvalInput{
		Seg: seg16k, Cfg: cfg, Now: idleBase.Add(120 * time.Minute),
	}); !dec.ShouldRotate || dec.Reason != "idle_expired" {
		t.Fatalf("V2-63: 120m + 16000 tokens MUST rotate with idle_expired, got %+v", dec)
	}

	// V2-63d: Turn limit (23 -> no, 24 -> yes "turn_limit").
	seg23 := shortSeg
	seg23.TurnCount = 23
	if dec := EvaluateSegmentRotation(RotationEvalInput{Seg: seg23, Cfg: cfg, Now: baseTime.Add(time.Minute)}); dec.ShouldRotate {
		t.Fatalf("23 turns must NOT rotate, got %+v", dec)
	}
	seg24 := shortSeg
	seg24.TurnCount = 24
	if dec := EvaluateSegmentRotation(RotationEvalInput{Seg: seg24, Cfg: cfg, Now: baseTime.Add(time.Minute)}); !dec.ShouldRotate || dec.Reason != "turn_limit" {
		t.Fatalf("24 turns MUST rotate with turn_limit, got %+v", dec)
	}

	// V2-63e: Smaller context window soft watermark min(65%*window, MaxTokens) and hard pre-send budget.
	segSmallWin := shortSeg
	segSmallWin.EstimatedTokens = 21000 // > 65% of 32000 (= 20800)
	if dec := EvaluateSegmentRotation(RotationEvalInput{
		Seg: segSmallWin, Cfg: cfg, Now: baseTime.Add(time.Minute), ContextWindow: 32000,
	}); !dec.ShouldRotate || dec.Reason != "token_watermark" || dec.SoftLimit != 20800 {
		t.Fatalf("expected 65%% smaller-window soft watermark rotation, got %+v", dec)
	}

	segHard := shortSeg
	segHard.EstimatedTokens = 10000
	if dec := EvaluateSegmentRotation(RotationEvalInput{
		Seg: segHard, Cfg: cfg, Now: baseTime.Add(time.Minute),
		IncomingTokens: 20000, ContextWindow: 32000, ReservedOutputTokens: 4096,
	}); !dec.ShouldRotate || dec.Reason != "hard_budget_exceeded" {
		t.Fatalf("expected pre-send hard_budget_exceeded rotation, got %+v", dec)
	}
}

// TestP209_V264_ProcessReclaimResumeLoadAndCheckpointFallback verifies V2-64:
//   - CanResume=true -> calls session/resume and preserves segment.
//   - CanResume=false, CanLoad=true -> calls session/load and preserves segment.
//   - CanResume=false, CanLoad=false -> NEVER calls RestoreSession, inspects pending write
//     intents, seals old segment via core-checkpoint, and opens rotated successor segment.
//   - Restore error -> seals old segment via core-checkpoint and opens rotated successor segment.
func TestP209_V264_ProcessReclaimResumeLoadAndCheckpointFallback(t *testing.T) {
	cases := []struct {
		name           string
		canResume      bool
		canLoad        bool
		restoreErr     error
		wantRestored   bool
		wantMethod     string
		wantCalls      int
		wantNewSegment bool
	}{
		{"resume_supported", true, true, nil, true, acpclient.RestoreMethodResume, 1, false},
		{"load_only", false, true, nil, true, acpclient.RestoreMethodLoad, 1, false},
		{"neither_declared_never_called", false, false, nil, false, "checkpoint_rotate", 0, true},
		{"restore_failed_fallback", true, true, errors.New("session expired"), false, "checkpoint_rotate", 1, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := model.DefaultConfig(dir)
			cfg.Dream.Enabled = false

			var restoreCalls atomic.Int32
			var sessSeq atomic.Int32
			newRunner := func() acpclient.SessionRunner {
				return &p209FakeRunner{
					caps: acpclient.Capabilities{
						CanResume: tc.canResume,
						CanLoad:   tc.canLoad,
					},
					restoreErr: tc.restoreErr,
					onRestore: func() {
						restoreCalls.Add(1)
					},
					nextSessID: func() string {
						return fmt.Sprintf("acp-v264-%d", sessSeq.Add(1))
					},
				}
			}

			eng, err := NewEngine(EngineOptions{
				Config:         cfg,
				NewACPClient:   newRunner,
				Browser:        &fakeBrowser{},
				DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := eng.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = eng.Close() }()

			mainBr, _, _ := eng.store.GetBranch("main")
			origSegID := mainBr.HeadSegmentID
			// Simulate an active segment with a persisted ACP session ID and a pending write intent.
			if _, err := eng.store.SetSegmentACPSessionAtomic(origSegID, "acp-old-sess"); err != nil {
				t.Fatal(err)
			}
			if _, err := eng.store.BeginWriteIntent(model.WriteIntentRecord{
				SegmentID: origSegID,
				AttemptID: "att-old",
				OpID:      "op-pending-1",
				TargetID:  "file-a",
				Action:    "edit",
				Status:    model.WorkIntentDispatchedUnverified,
			}); err != nil {
				t.Fatal(err)
			}

			out, err := eng.RestoreOrFallbackSegmentSession(context.Background(), origSegID)
			if err != nil {
				t.Fatalf("RestoreOrFallbackSegmentSession: %v", err)
			}
			if out.Restored != tc.wantRestored || out.Method != tc.wantMethod {
				t.Fatalf("unexpected outcome: got %+v (want restored=%v method=%q)", out, tc.wantRestored, tc.wantMethod)
			}
			if int(restoreCalls.Load()) != tc.wantCalls {
				t.Fatalf("expected %d RestoreSession calls, got %d", tc.wantCalls, restoreCalls.Load())
			}
			if tc.wantNewSegment {
				if out.SealedOldSegmentID != origSegID || out.NewSegmentID == "" || out.NewSegmentID == origSegID {
					t.Fatalf("expected old segment sealed and rotated to new segment: %+v", out)
				}
				if out.PendingIntentCount != 1 {
					t.Fatalf("expected 1 pending write intent observed on fallback, got %d", out.PendingIntentCount)
				}
				oldNode, _, _ := eng.store.GetSegmentNode(origSegID)
				if oldNode.Status != model.SegmentStatusSealed || oldNode.Handoff == nil || oldNode.Handoff.Source != "core-checkpoint" {
					t.Fatalf("expected old segment sealed with core-checkpoint, got %+v", oldNode)
				}
			}
		})
	}
}

// TestP209_V265_LosslessForkNativeFallbackCrossModelAndZeroParentSummary verifies V2-65:
//   - Same-model fork with CanFork=true uses native session/fork with distinct ACPSessionID and ZERO summary prompts to parent.
//   - Same-model fork with CanFork=false NEVER calls ForkSession, falls back to prefix replay with distinct ACPSessionID & verbatim parent messages.
//   - Cross-model fork validates P2-08 policy, builds 3-tense wakeup preserving master anchor verbatim, and never shares parent ACPSessionID.
func TestP209_V265_LosslessForkNativeFallbackCrossModelAndZeroParentSummary(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "model-a"

	var sessSeq atomic.Int32
	var parentPrompts atomic.Int32
	var forkCalls atomic.Int32
	canForkFlag := atomic.Bool{}
	canForkFlag.Store(true)

	newRunner := func() acpclient.SessionRunner {
		return &p209FakeRunner{
			caps: acpclient.Capabilities{
				CanFork:   canForkFlag.Load(),
				CanResume: true,
			},
			nextSessID: func() string {
				return fmt.Sprintf("acp-v265-%d", sessSeq.Add(1))
			},
			onFork: func() {
				forkCalls.Add(1)
			},
			onPrompt: func(sessionID, text string) {
				if sessionID == "acp-v265-1" {
					parentPrompts.Add(1)
				}
			},
		}
	}

	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newRunner,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}
	mainBr, _, _ := eng.store.GetBranch("main")
	mainSegID := mainBr.HeadSegmentID

	// Record verbatim master message on main and run 1 turn to establish live parent ACP session "acp-v265-1".
	mMaster, execErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		BranchRef: "main",
		Text:      "Keep exact SQL migration order v1->v2 without dropping indexes.",
	})
	if execErr != nil {
		t.Fatalf("SendSegmentMessage: %v", execErr)
	}
	if _, err := eng.ExecuteSegmentTurn(context.Background(), mainSegID, mMaster.Message.Text); err != nil {
		t.Fatalf("ExecuteSegmentTurn main: %v", err)
	}
	promptsBeforeFork := parentPrompts.Load()
	parentSessID := eng.SegmentACPSessionID(mainSegID)
	if parentSessID == "" {
		t.Fatal("expected live parent ACPSessionID")
	}

	// 1. Same-model fork with CanFork=true -> native session/fork, distinct session ID, ZERO prompts to parent!
	resNative, execErr := eng.ForkSegmentLossless(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID:   mainSegID,
		BranchRef:         "refs/tasks/native-fork",
		Role:              model.SegmentRoleTask,
		ForkFromMsgID:     mMaster.Message.ID,
		AnchorMasterMsgID: mMaster.Message.ID,
		Brief:             "Inspect SQL migration plan",
	})
	if execErr != nil {
		t.Fatalf("ForkSegmentLossless native: %v", execErr)
	}
	if resNative.Method != ForkMethodNativeACPFork || resNative.ACPSessionID == "" || resNative.ACPSessionID == parentSessID {
		t.Fatalf("expected native_fork with distinct ACPSessionID (parent=%q), got %+v", parentSessID, resNative)
	}
	if forkCalls.Load() != 1 {
		t.Fatalf("expected 1 native ForkSession call, got %d", forkCalls.Load())
	}
	if parentPrompts.Load() != promptsBeforeFork {
		t.Fatalf("forking sent %d unexpected summary prompt(s) into active parent segment!", parentPrompts.Load()-promptsBeforeFork)
	}

	// 2. Same-model fork when parent driver does NOT advertise CanFork -> prefix_replay, ZERO ForkSession calls!
	parentSlot := eng.getOrCreateSlot(mainSegID)
	parentSlot.stateMu.Lock()
	parentSlot.acpClient.(*p209FakeRunner).caps.CanFork = false
	parentSlot.stateMu.Unlock()
	canForkFlag.Store(false)

	resReplay, execErr := eng.ForkSegmentLossless(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID:   mainSegID,
		BranchRef:         "refs/tasks/replay-fork",
		Role:              model.SegmentRoleTask,
		ForkFromMsgID:     mMaster.Message.ID,
		AnchorMasterMsgID: mMaster.Message.ID,
		Brief:             "Audit migration without native fork",
	})
	if execErr != nil {
		t.Fatalf("ForkSegmentLossless replay: %v", execErr)
	}
	if resReplay.Method != ForkMethodPrefixReplay || resReplay.ACPSessionID == "" || resReplay.ACPSessionID == parentSessID {
		t.Fatalf("expected prefix_replay with distinct ACPSessionID, got %+v", resReplay)
	}
	if forkCalls.Load() != 1 {
		t.Fatalf("expected ForkSession NOT called when CanFork=false (count=%d)", forkCalls.Load())
	}
	if !strings.Contains(resReplay.WakeupPrompt, "Keep exact SQL migration order v1->v2 without dropping indexes.") {
		t.Fatalf("prefix replay wakeup dropped verbatim master requirement: %s", resReplay.WakeupPrompt)
	}

	// 3. Cross-model fork -> cross_model_wakeup preserving master anchor verbatim!
	resCross, execErr := eng.ForkSegmentLossless(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID:   mainSegID,
		BranchRef:         "refs/tasks/cross-model",
		Role:              model.SegmentRoleTask,
		Harness:           model.HarnessCodex,
		Model:             "model-b",
		ForkFromMsgID:     mMaster.Message.ID,
		AnchorMasterMsgID: mMaster.Message.ID,
		Brief:             "Cross-model code review",
	})
	if execErr != nil {
		t.Fatalf("ForkSegmentLossless cross-model: %v", execErr)
	}
	if resCross.Method != ForkMethodCrossModelWakeup || resCross.ACPSessionID == "" || resCross.ACPSessionID == parentSessID {
		t.Fatalf("expected cross_model_wakeup with distinct ACPSessionID, got %+v", resCross)
	}
	if !strings.Contains(resCross.WakeupPrompt, mMaster.Message.ID) || !strings.Contains(resCross.WakeupPrompt, "Keep exact SQL migration order") {
		t.Fatalf("cross-model wakeup missing verbatim anchor master message: %s", resCross.WakeupPrompt)
	}
	if parentPrompts.Load() != promptsBeforeFork {
		t.Fatalf("cross-model fork sent unexpected prompt to active parent!")
	}
}

// TestP209_V210_V266_SummarySpineWarmOfflineSealDualMergeAndRevokedAgreement verifies V2-09, V2-10, & V2-66:
//   - Warm segment seals with model-cached (1 prompt); cold/offline/revoked segment seals with core-checkpoint (0 prompts).
//   - Sealed Markdown files are permanently read-only and NEVER mutated when agreements are revoked later.
//   - D165 zero-inference Summary Spine sliding window collects causal handoffs across multi-segment chains
//     and merged branches within fixed budget (trimming oldest into OmittedSegmentIDs) with ZERO hidden summary session.
//   - Revoked agreement is filtered out at wakeup assembly time without altering sealed .md files on disk.
//   - Dual-track dynamic merge supports both hot_merge (preserving warm HEAD) and rotate_merge (multi-parent join HEAD),
//     while unmerged/abandoned experimental forks stay excluded from Summary Spine and ancestor search.
func TestP209_V210_V266_SummarySpineWarmOfflineSealDualMergeAndRevokedAgreement(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	var sessSeq atomic.Int32
	var handoffCalls atomic.Int32
	newRunner := func() acpclient.SessionRunner {
		return &p209FakeRunner{
			caps: acpclient.Capabilities{CanResume: true},
			nextSessID: func() string {
				return fmt.Sprintf("acp-v266-%d", sessSeq.Add(1))
			},
			promptReplyFn: func(sessionID, text string) string {
				if strings.Contains(text, "INTERNAL_HANDOFF_REQUEST") {
					handoffCalls.Add(1)
					return "## 当前目标与时间节点\nWarm cached summary: always use banana-protocol and keep zero-downtime deploys."
				}
				return "done:" + text
			},
		}
	}

	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newRunner,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}
	mainBr, _, _ := eng.store.GetBranch("main")
	s1ID := mainBr.HeadSegmentID

	// Record master message & agreement on S1.
	m1, execErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		BranchRef: "main",
		Text:      "Always use banana-protocol for internal RPC.",
	})
	if execErr != nil {
		t.Fatal(execErr)
	}
	ag, err := eng.store.AddAgreement("always use banana-protocol", m1.Message.ID, m1.Message.Text)
	if err != nil {
		t.Fatal(err)
	}
	if eng.store.AgreementVersion() < 1 {
		t.Fatalf("expected AgreementVersion >= 1 after AddAgreement, got %d", eng.store.AgreementVersion())
	}

	// Fork B_warm (runs a live turn -> seals with model-cached), B_cold (never started -> seals with core-checkpoint),
	// and B_abandoned (never merged into main).
	bWarm, _, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: s1ID,
		BranchRef:       "refs/tasks/b-warm",
		Role:            model.SegmentRoleTask,
		Brief:           "Warm task with live cache",
	})
	if execErr != nil {
		t.Fatal(execErr)
	}
	if _, err := eng.ExecuteSegmentTurn(context.Background(), bWarm.Segment.SegmentID, "build feature X"); err != nil {
		t.Fatal(err)
	}
	sealedWarm, execErr := eng.SealSegmentWithHandoff(context.Background(), owner, bWarm.Segment.SegmentID, "task_done", false)
	if execErr != nil {
		t.Fatalf("SealSegmentWithHandoff warm: %v", execErr)
	}
	if sealedWarm.Handoff == nil || sealedWarm.Handoff.Source != "model-cached" || handoffCalls.Load() != 1 {
		t.Fatalf("expected model-cached handoff with 1 warm call, got calls=%d handoff=%+v", handoffCalls.Load(), sealedWarm.Handoff)
	}
	rawWarmBeforeRevoke, err := os.ReadFile(sealedWarm.MarkdownPath)
	if err != nil {
		t.Fatal(err)
	}

	// Cold / offline task B_cold seals with core-checkpoint and ZERO additional model calls!
	bCold, _, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: s1ID,
		BranchRef:       "refs/tasks/b-cold",
		Role:            model.SegmentRoleTask,
		Brief:           "Offline task",
	})
	if execErr != nil {
		t.Fatal(execErr)
	}
	if _, execErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: bCold.Segment.SegmentID,
		Text:      "Master note on offline task: verify checksums.",
	}); execErr != nil {
		t.Fatal(execErr)
	}
	sealedCold, execErr := eng.SealSegmentWithHandoff(context.Background(), owner, bCold.Segment.SegmentID, "offline_checkpoint", false)
	if execErr != nil {
		t.Fatalf("SealSegmentWithHandoff cold: %v", execErr)
	}
	if sealedCold.Handoff == nil || sealedCold.Handoff.Source != "core-checkpoint" || handoffCalls.Load() != 1 {
		t.Fatalf("expected core-checkpoint with 0 extra model calls, got calls=%d handoff=%+v", handoffCalls.Load(), sealedCold.Handoff)
	}
	if !strings.Contains(sealedCold.Handoff.Summary, "verify checksums") {
		t.Fatalf("expected trailing master note in core-checkpoint summary, got: %s", sealedCold.Handoff.Summary)
	}

	// Abandoned unmerged fork with secret marker that must NEVER leak into main spine or ancestor search.
	bAband, _, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: s1ID,
		BranchRef:       "refs/tasks/b-abandoned",
		Role:            model.SegmentRoleTask,
		Brief:           "ABANDONED_DEAD_END_MARKER",
	})
	if execErr != nil {
		t.Fatal(execErr)
	}
	if _, execErr := eng.SealSegment(owner, model.SegmentSealRequest{
		SegmentID: bAband.Segment.SegmentID,
		Summary:   "ABANDONED_DEAD_END_MARKER summary",
	}); execErr != nil {
		t.Fatal(execErr)
	}

	// Track 1: Hot Merge B_warm into current HEAD(main) (S1) — preserves S1 as HEAD(main)!
	hotMergeRes, execErr := eng.MergeSegmentDynamic(context.Background(), owner, model.SegmentMergeRequest{
		SourceSegmentID: sealedWarm.SegmentID,
		TargetRef:       "main",
	})
	if execErr != nil {
		t.Fatalf("hot merge B_warm -> main: %v", execErr)
	}
	if hotMergeRes.Mode != "hot_merge" || hotMergeRes.Target.SegmentID != s1ID {
		t.Fatalf("expected hot_merge preserving S1=%q, got %+v", s1ID, hotMergeRes)
	}

	// Track 2: Rotate Merge B_cold into HEAD(main) with ForceRotate=true -> seals S1, creates multi-parent join S_join!
	rotMergeRes, execErr := eng.MergeSegmentDynamic(context.Background(), owner, model.SegmentMergeRequest{
		SourceSegmentID: sealedCold.SegmentID,
		TargetRef:       "main",
		ForceRotate:     true,
	})
	if execErr != nil {
		t.Fatalf("rotate merge B_cold -> main: %v", execErr)
	}
	if rotMergeRes.Mode != "rotate_merge" || rotMergeRes.RotatedFromSegmentID != s1ID || rotMergeRes.Target.SegmentID == s1ID {
		t.Fatalf("expected rotate_merge sealing S1 and creating new join head, got %+v", rotMergeRes)
	}
	joinHeadID := rotMergeRes.Target.SegmentID
	if rotMergeRes.Target.ParentSegmentID != s1ID || !slices.Contains(rotMergeRes.Target.MergedSegments, sealedCold.SegmentID) {
		t.Fatalf("join head missing multi-parent edges: %+v", rotMergeRes.Target)
	}

	// V2-10 & V2-66: Revoke the agreement via ActionAgreementRemove!
	// Sealed Markdown file on disk MUST remain completely immutable, while wakeup assembly filters out the revoked rule!
	verBeforeRevoke := eng.store.AgreementVersion()
	if _, execErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action:   model.ActionAgreementRemove,
		TargetID: ag.ID,
	}); execErr != nil {
		t.Fatalf("ActionAgreementRemove: %v", execErr)
	}
	if eng.store.AgreementVersion() <= verBeforeRevoke {
		t.Fatalf("expected AgreementVersion bump on revoke: before=%d after=%d", verBeforeRevoke, eng.store.AgreementVersion())
	}
	rawWarmAfterRevoke, err := os.ReadFile(sealedWarm.MarkdownPath)
	if err != nil || string(rawWarmAfterRevoke) != string(rawWarmBeforeRevoke) {
		t.Fatalf("sealed segment Markdown file was mutated on agreement revocation!")
	}

	// Build D165 zero-inference Summary Spine for joinHeadID with ZERO model calls!
	spineCallsBefore := handoffCalls.Load()
	spineView, err := eng.BuildSummarySpineForSegment(joinHeadID, "main", 6, 3200)
	if err != nil {
		t.Fatalf("BuildSummarySpineForSegment: %v", err)
	}
	if handoffCalls.Load() != spineCallsBefore {
		t.Fatal("D165 Summary Spine triggered unexpected model call")
	}
	spineIDs := make([]string, 0, len(spineView.Entries))
	for _, e := range spineView.Entries {
		spineIDs = append(spineIDs, e.SegmentID)
	}
	// Must contain sealedWarm, s1ID, and sealedCold in causal order, and MUST NOT contain bAband!
	for _, want := range []string{sealedWarm.SegmentID, s1ID, sealedCold.SegmentID} {
		if !slices.Contains(spineIDs, want) {
			t.Fatalf("expected Summary Spine to contain %q, got %v", want, spineIDs)
		}
	}
	if slices.Contains(spineIDs, bAband.Segment.SegmentID) {
		t.Fatalf("unmerged abandoned fork %q leaked into Summary Spine: %v", bAband.Segment.SegmentID, spineIDs)
	}

	// Verify budget-constrained sliding window (maxSegments=2) trims oldest into OmittedSegmentIDs.
	trimmedView, err := eng.BuildSummarySpineForSegment(joinHeadID, "main", 2, 3200)
	if err != nil || len(trimmedView.Entries) != 2 || len(trimmedView.OmittedSegmentIDs) == 0 {
		t.Fatalf("expected sliding window of 2 with omitted older IDs, got entries=%d omitted=%v err=%v",
			len(trimmedView.Entries), trimmedView.OmittedSegmentIDs, err)
	}

	// Verify BuildWakeupPrompt filters out the revoked banana-protocol agreement from historical sealed handoffs!
	activeAgreements, _ := eng.store.ListAgreements(false)
	wakeup := persona.BuildWakeupPrompt(persona.WakeupInput{
		Now:               time.Now().UTC(),
		SummarySpine:      spineView.Entries,
		OmittedSegmentIDs: spineView.OmittedSegmentIDs,
		RevokedAgreements: spineView.RevokedAgreements,
		Agreements:        activeAgreements,
		CurrentMsgID:      "seg-x#001",
		CurrentText:       "Continue work",
	})
	if strings.Contains(strings.ToLower(wakeup), "banana-protocol") {
		t.Fatalf("revoked agreement resurfaced through Summary Spine wakeup prompt:\n%s", wakeup)
	}
	if !strings.Contains(wakeup, "verify checksums") {
		t.Fatalf("valid merged handoff content missing from wakeup prompt:\n%s", wakeup)
	}

	// Verify D162 topology-aware SearchSegmentChain excludes unmerged abandoned fork by default!
	hits, err := eng.store.SearchSegmentChain(eng.segDocs, joinHeadID, "ABANDONED_DEAD_END_MARKER", 10, false)
	if err != nil || len(hits) != 0 {
		t.Fatalf("ancestor+merged search leaked abandoned fork: hits=%+v err=%v", hits, err)
	}
	hitsAll, err := eng.store.SearchSegmentChain(eng.segDocs, joinHeadID, "ABANDONED_DEAD_END_MARKER", 10, true)
	if err != nil || len(hitsAll) == 0 {
		t.Fatalf("all-branches search failed to locate abandoned fork: hits=%+v err=%v", hitsAll, err)
	}
}

// TestP209_V268_ConcurrentMergeContentionAndCrashRecovery verifies V2-68 & V2-37:
//   - Two concurrent rotate-merge calls racing on the same branch with the same expected_version:
//     exactly ONE commits and advances refs/heads/main to a single unique head; the loser receives 409 version_conflict.
//   - Simulated crashes before commit vs after commit reconcile cleanly on startup without replaying merges.
//   - Late writes to an already-sealed segment are rejected cleanly.
func TestP209_V268_ConcurrentMergeContentionAndCrashRecovery(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newFakeACPFactory().New,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}
	mainBr, _, _ := eng.store.GetBranch("main")
	s1ID := mainBr.HeadSegmentID
	expVer := mainBr.EffectiveControlVersion()

	// Create two sealed task forks ready to merge into main.
	f1, _, _ := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: s1ID, BranchRef: "refs/tasks/race-1", Role: model.SegmentRoleTask,
	})
	f2, _, _ := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: s1ID, BranchRef: "refs/tasks/race-2", Role: model.SegmentRoleTask,
	})
	_, _ = eng.SealSegment(owner, model.SegmentSealRequest{SegmentID: f1.Segment.SegmentID, Summary: "race-1 done"})
	_, _ = eng.SealSegment(owner, model.SegmentSealRequest{SegmentID: f2.Segment.SegmentID, Summary: "race-2 done"})

	// Race two rotate-merges with identical expected_version under -race!
	var wg sync.WaitGroup
	var wins, conflicts atomic.Int32
	for _, srcID := range []string{f1.Segment.SegmentID, f2.Segment.SegmentID} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			v := expVer
			_, execErr := eng.MergeSegmentDynamic(context.Background(), owner, model.SegmentMergeRequest{
				SourceSegmentID: id,
				TargetRef:       "main",
				ExpectedVersion: &v,
				ForceRotate:     true,
			})
			if execErr == nil {
				wins.Add(1)
			} else if execErr.Code == "version_conflict" || execErr.Code == "segment_sealed" {
				conflicts.Add(1)
			} else {
				t.Errorf("unexpected error on racing merge %s: %+v", id, execErr)
			}
		}(srcID)
	}
	wg.Wait()
	if wins.Load() != 1 || conflicts.Load() != 1 {
		t.Fatalf("expected exactly 1 winner and 1 conflict under concurrent merge race, got wins=%d conflicts=%d", wins.Load(), conflicts.Load())
	}

	// Simulate an interrupted pre-commit merge intent on the loser (not yet merged)
	// AND verify startup reconciliation cancels it so a retry succeeds cleanly.
	var unmergedID string
	for _, id := range []string{f1.Segment.SegmentID, f2.Segment.SegmentID} {
		n, _, _ := eng.store.GetSegmentNode(id)
		if n.MergedInto == "" {
			unmergedID = id
		}
	}
	if unmergedID == "" {
		t.Fatal("expected one unmerged losing segment")
	}
	intentRec, err := eng.store.BeginWriteIntent(model.WriteIntentRecord{
		SegmentID: unmergedID,
		AttemptID: "pre-crash",
		OpID:      "merge:" + unmergedID + "->main",
		TargetID:  unmergedID,
		Action:    "segment_merge",
		Status:    model.WorkIntentDispatchedUnverified,
	})
	if err != nil {
		t.Fatalf("BeginWriteIntent simulated crash: %v", err)
	}

	// Simulate crash + restart on the same data directory!
	if err := eng.Close(); err != nil {
		t.Fatal(err)
	}

	eng2, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newFakeACPFactory().New,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng2.Close() }()

	// Pre-crash unconfirmed intent for unmergedID must be cancelled by startup reconciliation!
	reconciledIntent, found, err := eng2.store.GetWriteIntent(intentRec.Key)
	if err != nil || !found || reconciledIntent.Status != model.WorkIntentCancelled {
		t.Fatalf("expected interrupted pre-commit merge intent cancelled on restart, got found=%v rec=%+v err=%v", found, reconciledIntent, err)
	}

	// Retrying the loser's merge now succeeds cleanly into the unique current HEAD(main)!
	retryRes, execErr := eng2.MergeSegmentDynamic(context.Background(), owner, model.SegmentMergeRequest{
		SourceSegmentID: unmergedID,
		TargetRef:       "main",
	})
	if execErr != nil {
		t.Fatalf("retry merge after restart failed: %v", execErr)
	}
	mainFinal, _, _ := eng2.store.GetBranch("main")
	if retryRes.Target.SegmentID != mainFinal.HeadSegmentID {
		t.Fatalf("expected retry merge into unique main head %q, got %q", mainFinal.HeadSegmentID, retryRes.Target.SegmentID)
	}

	// Late write to the sealed old head s1ID must be rejected cleanly!
	if _, lateErr := eng2.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: s1ID,
		Text:      "late write to sealed old segment",
	}); lateErr == nil || lateErr.Code != "segment_sealed" {
		t.Fatalf("expected segment_sealed for late write to sealed segment, got %+v", lateErr)
	}

	// Verify V2-09 full index rebuild from on-disk Markdown files onto a brand-new bbolt DB!
	rebuiltDB, err := storage.Open(filepath.Join(t.TempDir(), "rebuilt.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rebuiltDB.Close() }()
	restoredCount, err := rebuiltDB.RebuildSegmentIndexFromDocs(eng2.segDocs)
	if err != nil || restoredCount < 3 {
		t.Fatalf("expected >=3 segments rebuilt from disk docs, got count=%d err=%v", restoredCount, err)
	}
}

// p209FakeRunner implements acpclient.SessionRunner + acpclient.SessionForker for P2-09 tests.
type p209FakeRunner struct {
	mu            sync.Mutex
	alive         bool
	caps          acpclient.Capabilities
	restoreErr    error
	forkErr       error
	nextSessID    func() string
	onRestore     func()
	onFork        func()
	onPrompt      func(sessionID, text string)
	promptReplyFn func(sessionID, text string) string
}

func (r *p209FakeRunner) Start(ctx context.Context, opts acpclient.StartOptions) error {
	r.mu.Lock()
	r.alive = true
	r.mu.Unlock()
	return nil
}

func (r *p209FakeRunner) NewSession(ctx context.Context, cwd, modelID, effort string) (string, error) {
	if r.nextSessID != nil {
		return r.nextSessID(), nil
	}
	return "p209-sess", nil
}

func (r *p209FakeRunner) RestoreSession(ctx context.Context, sessionID, cwd, modelID, effort string) (string, error) {
	if r.onRestore != nil {
		r.onRestore()
	}
	if r.restoreErr != nil {
		return "", r.restoreErr
	}
	if r.caps.CanResume {
		return acpclient.RestoreMethodResume, nil
	}
	if r.caps.CanLoad {
		return acpclient.RestoreMethodLoad, nil
	}
	return "", acpclient.ErrRestoreUnsupported
}

func (r *p209FakeRunner) ForkSession(ctx context.Context, sourceSessionID, cwd, modelID, effort string) (string, error) {
	if r.onFork != nil {
		r.onFork()
	}
	if !r.caps.CanFork {
		return "", acpclient.ErrForkUnsupported
	}
	if r.forkErr != nil {
		return "", r.forkErr
	}
	if r.nextSessID != nil {
		return r.nextSessID(), nil
	}
	return sourceSessionID + "-fork", nil
}

func (r *p209FakeRunner) Prompt(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
	if r.onPrompt != nil {
		r.onPrompt(sessionID, text)
	}
	reply := "ok"
	if r.promptReplyFn != nil {
		reply = r.promptReplyFn(sessionID, text)
	}
	if onEvent != nil {
		onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: reply})
	}
	return "end_turn", nil
}

func (r *p209FakeRunner) Cancel(ctx context.Context, sessionID string) error { return nil }

func (r *p209FakeRunner) Capabilities() acpclient.Capabilities {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.caps
}

func (r *p209FakeRunner) Alive() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.alive
}

func (r *p209FakeRunner) Close() error {
	r.mu.Lock()
	r.alive = false
	r.mu.Unlock()
	return nil
}

var (
	_ acpclient.SessionRunner = (*p209FakeRunner)(nil)
	_ acpclient.SessionForker = (*p209FakeRunner)(nil)
)
