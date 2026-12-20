package core

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

// VerifyTakeoverEnvironment validates repository state, branch, head commit, uncommitted changes,
// filesystem permissions, required tools, login availability, and worktree/login isolation
// BEFORE launching a cross-harness takeover attempt (V2-56).
// Different execution attempts NEVER implicitly share a worktree or login state.
func (e *Engine) VerifyTakeoverEnvironment(
	ctx context.Context,
	task model.ManagedTask,
	priorAttempt *model.TaskAttempt,
	targetHarness model.HarnessKind,
	targetWorktree string,
	targetLoginFP string,
	provided *model.TakeoverEnvSnapshot,
) model.TakeoverEnvCheckResult {
	var snap model.TakeoverEnvSnapshot
	if provided != nil {
		snap = *provided
	} else if inspector := e.getTakeoverEnvInspector(); inspector != nil {
		if inspected, err := inspector.InspectTakeoverEnv(ctx, task, priorAttempt, targetWorktree, targetHarness, targetLoginFP); err == nil {
			snap = inspected
		} else {
			return model.TakeoverEnvCheckResult{
				Passed:          false,
				BlockingReasons: []string{"env_inspection_failed: " + sanitizeTaskError(err.Error())},
				Summary:         "failed to inspect target takeover environment",
			}
		}
	} else {
		snap = e.defaultInspectTakeoverEnv(task, priorAttempt, targetWorktree, targetHarness, targetLoginFP)
	}

	var reasons []string

	// 1. Check worktree path existence & implicit worktree sharing across attempts (V2-56).
	effTargetWT := strings.TrimSpace(firstNonEmptyString(snap.ActualWorktreePath, targetWorktree))
	if priorAttempt != nil && strings.TrimSpace(priorAttempt.WorktreePath) != "" && effTargetWT != "" {
		priorClean := filepath.Clean(priorAttempt.WorktreePath)
		targetClean := filepath.Clean(effTargetWT)
		if strings.EqualFold(priorClean, targetClean) {
			if !snap.ExplicitSharedWorktreeOK {
				reasons = append(reasons, fmt.Sprintf("implicit_worktree_sharing_forbidden: attempt %s already bound to %q; bind an isolated working copy or explicitly verify handoff", priorAttempt.ID, priorClean))
			} else if priorAttempt.LocalProcessActive && !priorAttempt.LocalProcessStopped {
				reasons = append(reasons, fmt.Sprintf("prior_attempt_local_process_active: cannot reuse worktree %q while attempt %s is not confirmed stopped", priorClean, priorAttempt.ID))
			}
		}
	}

	// 2. Check implicit login environment sharing across attempts / harnesses (V2-56, V2-50).
	effLoginFP := strings.TrimSpace(firstNonEmptyString(snap.LoginEnvFingerprint, targetLoginFP))
	if effLoginFP == "" && targetHarness != "" {
		if pol, ok := e.GetHarnessPolicy(string(targetHarness)); ok {
			effLoginFP = strings.TrimSpace(pol.LoginEnvFingerprint)
		}
	}
	if priorAttempt != nil &&
		priorAttempt.Harness != "" &&
		targetHarness != "" &&
		!strings.EqualFold(string(priorAttempt.Harness), string(targetHarness)) &&
		strings.TrimSpace(priorAttempt.LoginEnvFingerprint) != "" &&
		effLoginFP != "" &&
		strings.TrimSpace(priorAttempt.LoginEnvFingerprint) == effLoginFP &&
		!snap.ExplicitSharedLoginOK {
		reasons = append(reasons, fmt.Sprintf("implicit_login_sharing_forbidden: target harness %q shares login environment fingerprint with prior attempt %s (%s)", targetHarness, priorAttempt.ID, priorAttempt.Harness))
	}

	// 3. Check repository identity (same repo name with different state / repo hint mismatch).
	if expRepo := strings.TrimSpace(snap.ExpectedRepoHint); expRepo != "" {
		actRepo := strings.TrimSpace(snap.ActualRepoHint)
		if actRepo == "" || !strings.EqualFold(expRepo, actRepo) {
			reasons = append(reasons, fmt.Sprintf("repo_mismatch: expected %q, got %q", expRepo, actRepo))
		}
	}

	// 4. Check Git branch and HEAD commit consistency.
	if expBranch := strings.TrimSpace(snap.ExpectedBranch); expBranch != "" {
		actBranch := strings.TrimSpace(snap.ActualBranch)
		if actBranch == "" || actBranch != expBranch {
			reasons = append(reasons, fmt.Sprintf("branch_mismatch: expected %q, got %q", expBranch, actBranch))
		}
	}
	if expCommit := strings.TrimSpace(snap.ExpectedHeadCommit); expCommit != "" {
		actCommit := strings.TrimSpace(snap.ActualHeadCommit)
		if actCommit == "" || actCommit != expCommit {
			reasons = append(reasons, fmt.Sprintf("commit_mismatch: expected %q, got %q", expCommit, actCommit))
		}
	}

	// 5. Check uncommitted working tree state.
	if snap.RequireCleanWorktree && len(snap.DirtyFiles) > 0 {
		reasons = append(reasons, fmt.Sprintf("unexpected_uncommitted_changes: %s", strings.Join(snap.DirtyFiles, ", ")))
	}
	if len(snap.ExpectedDirtyFiles) > 0 {
		for _, expFile := range snap.ExpectedDirtyFiles {
			if !slices.Contains(snap.DirtyFiles, expFile) {
				reasons = append(reasons, fmt.Sprintf("missing_expected_changes: %q not present in target worktree", expFile))
			}
		}
	}

	// 6. Check filesystem / directory permissions.
	if snap.PermissionsOK != nil && !*snap.PermissionsOK {
		msg := strings.TrimSpace(snap.PermissionError)
		if msg == "" {
			msg = "insufficient working copy permissions"
		}
		reasons = append(reasons, "permission_check_failed: "+msg)
	}

	// 7. Check required tools availability.
	missingTools := slices.Clone(snap.MissingTools)
	if len(snap.RequiredTools) > 0 && len(snap.AvailableTools) > 0 {
		for _, tool := range snap.RequiredTools {
			tName := strings.TrimSpace(tool)
			if tName != "" && !slices.Contains(snap.AvailableTools, tName) && !slices.Contains(missingTools, tName) {
				missingTools = append(missingTools, tName)
			}
		}
	} else if len(snap.RequiredTools) > 0 && len(snap.AvailableTools) == 0 && len(missingTools) == 0 && provided == nil {
		for _, tool := range snap.RequiredTools {
			tName := strings.TrimSpace(tool)
			if tName == "" {
				continue
			}
			if _, lookErr := exec.LookPath(tName); lookErr != nil {
				missingTools = append(missingTools, tName)
			}
		}
	}
	if len(missingTools) > 0 {
		reasons = append(reasons, fmt.Sprintf("required_tools_unavailable: %s", strings.Join(missingTools, ", ")))
	}

	// 8. Check target harness login / authentication availability.
	if snap.LoginAvailable != nil && !*snap.LoginAvailable {
		msg := strings.TrimSpace(snap.LoginError)
		if msg == "" {
			msg = fmt.Sprintf("harness %q login unavailable or expired", targetHarness)
		}
		reasons = append(reasons, "login_unavailable: "+msg)
	} else if targetHarness != "" {
		if avail, availReason, ok := e.GetHarnessAvailability(string(targetHarness)); ok && avail == model.AvailabilityUnauthenticated {
			msg := strings.TrimSpace(availReason)
			if msg == "" {
				msg = fmt.Sprintf("harness %q is unauthenticated", targetHarness)
			}
			reasons = append(reasons, "login_unavailable: "+msg)
		}
	}

	if len(reasons) > 0 {
		return model.TakeoverEnvCheckResult{
			Passed:          false,
			BlockingReasons: reasons,
			Summary:         "pre-takeover verification blocked: " + strings.Join(reasons, "; "),
		}
	}
	return model.TakeoverEnvCheckResult{
		Passed:  true,
		Summary: "worktree, branch, permissions, tools, and login verified",
	}
}

func (e *Engine) defaultInspectTakeoverEnv(
	task model.ManagedTask,
	priorAttempt *model.TaskAttempt,
	targetWorktree string,
	targetHarness model.HarnessKind,
	targetLoginFP string,
) model.TakeoverEnvSnapshot {
	permOK := true
	loginOK := true
	wt := strings.TrimSpace(targetWorktree)
	snap := model.TakeoverEnvSnapshot{
		ActualWorktreePath:  wt,
		PermissionsOK:       &permOK,
		LoginAvailable:      &loginOK,
		LoginEnvFingerprint: strings.TrimSpace(targetLoginFP),
	}
	if wt != "" {
		info, err := os.Stat(wt)
		if err != nil {
			permOK = false
			snap.PermissionError = err.Error()
		} else if !info.IsDir() {
			permOK = false
			snap.PermissionError = fmt.Sprintf("%q is not a directory", wt)
		}
	}
	if targetHarness != "" {
		if avail, availReason, ok := e.GetHarnessAvailability(string(targetHarness)); ok && avail == model.AvailabilityUnauthenticated {
			loginOK = false
			snap.LoginError = availReason
		}
		if snap.LoginEnvFingerprint == "" {
			if pol, ok := e.GetHarnessPolicy(string(targetHarness)); ok {
				snap.LoginEnvFingerprint = pol.LoginEnvFingerprint
			}
		}
	}
	return snap
}

// EvaluateTakeoverCandidates filters candidate (harness, model) pairs strictly through Core's
// P2-08 hard rules (CallPurposeAutonomousTakeover, AllowUse, AllowAutonomous, ForbidPaid,
// RequiredDataScope, PinnedModelOnly, harness availability, and prior-failed-combo anti-pingpong).
// Standing agreements NEVER override hard constraints (D121, V2-53, V2-54).
func (e *Engine) EvaluateTakeoverCandidates(
	task model.ManagedTask,
	candidates []model.HarnessModelCombo,
	agreements []model.Agreement,
) ([]model.HarnessModelCombo, []model.TakeoverCandidateEvaluation) {
	eligible := make([]model.HarnessModelCombo, 0, len(candidates))
	evals := make([]model.TakeoverCandidateEvaluation, 0, len(candidates))

	for _, cand := range candidates {
		h := cand.Harness
		m := strings.TrimSpace(cand.Model)
		eval := model.TakeoverCandidateEvaluation{
			Harness: h,
			Model:   m,
		}
		if h == "" || m == "" {
			eval.Eligible = false
			eval.Code = "invalid_candidate"
			eval.Reason = "harness and model are required"
			evals = append(evals, eval)
			continue
		}

		// 1. Anti-pingpong: reject any (harness, model) that already failed on this task (handoff.md §3).
		if comboAlreadyFailed(task.FailedCombos, h, m) {
			eval.Eligible = false
			eval.Code = "prior_combo_failed"
			eval.Reason = fmt.Sprintf("%s/%s already failed on task %s; ping-pong takeover blocked", h, m, task.ID)
			evals = append(evals, eval)
			continue
		}

		// 2. PinnedModelOnly hard constraint (cannot be overridden by agreements).
		if task.PinnedModelOnly && strings.TrimSpace(task.PreferredModel) != "" && m != strings.TrimSpace(task.PreferredModel) {
			eval.Eligible = false
			eval.Code = "pinned_model_mismatch"
			eval.Reason = fmt.Sprintf("task %s is pinned strictly to model %q; %q rejected", task.ID, task.PreferredModel, m)
			evals = append(evals, eval)
			continue
		}

		// 3. Per-harness live availability check.
		if avail, availReason, ok := e.GetHarnessAvailability(string(h)); ok {
			switch avail {
			case model.AvailabilityQuotaExhausted,
				model.AvailabilityUnauthenticated,
				model.AvailabilityNotInstalled,
				model.AvailabilityPolicyBlocked:
				eval.Eligible = false
				eval.Code = "harness_" + string(avail)
				eval.Reason = firstNonEmptyString(availReason, fmt.Sprintf("harness %q is %s", h, avail))
				evals = append(evals, eval)
				continue
			}
		}

		// 4. Unified P2-08 hard policy check with CallPurposeAutonomousTakeover & task constraints!
		// Never passes a one-shot manual grant: autonomous takeover MUST satisfy allow_use && allow_autonomous
		// plus hard cost (ForbidPaid) and data-destination (RequiredDataScope) rules (V2-54, V2-58).
		dec := e.EvaluateModelInvocation(string(h), m, model.CallPurposeAutonomousTakeover, nil, "", task.ID, task.ModelConstraints)
		if !dec.Allowed {
			eval.Eligible = false
			eval.Code = dec.Code
			eval.Reason = dec.Reason
			evals = append(evals, eval)
			continue
		}

		eval.Eligible = true
		eval.AgreementNote = matchAgreementHint(agreements, h, m)
		eligible = append(eligible, cand)
		evals = append(evals, eval)
	}

	return eligible, evals
}

func comboAlreadyFailed(failed []model.FailedComboRecord, h model.HarnessKind, m string) bool {
	for _, f := range failed {
		if strings.EqualFold(string(f.Harness), string(h)) && strings.TrimSpace(f.Model) == strings.TrimSpace(m) {
			return true
		}
	}
	return false
}

func matchAgreementHint(agreements []model.Agreement, h model.HarnessKind, m string) string {
	for _, ag := range agreements {
		if !ag.Active {
			continue
		}
		lower := strings.ToLower(ag.Text)
		if (m != "" && strings.Contains(lower, strings.ToLower(m))) ||
			(h != "" && strings.Contains(lower, strings.ToLower(string(h)))) {
			return ag.Text
		}
	}
	return ""
}

// TakeoverTask performs Dot-judged cross-harness forked takeover for a task (D121, V2-53, V2-54, V2-55, V2-56, V2-67):
//  1. Verifies optimistic task version and non-terminal state.
//  2. Enforces write-safety gates: blocks if any pending external write is unverified,
//     if an old local write process is not confirmed stopped, or if the worktree lease
//     is still needs_verification (V2-55, V2-67).
//  3. Evaluates candidate combos strictly via Core P2-08 hard policy (CallPurposeAutonomousTakeover,
//     ForbidPaid, RequiredDataScope, anti-pingpong) — standing agreements NEVER override hard limits (V2-54).
//  4. Invokes Dot's judge (NO global fallback chain!). When no judge is available, parks in
//     "waiting_judge" with preserved evidence (V2-54).
//  5. Verifies target working copy, branch, diff, permissions, tools, login, and worktree/login
//     isolation (V2-56).
//  6. Seals old segment B1 via core-checkpoint (0 calls to exhausted/revoked model), revokes B1
//     attempt credentials, and forks new cross-harness segment B2 from B1 preserving TaskID,
//     AnchorMasterMsgID, AcceptanceCriteria, B1 factual handoff, and reused PR refs — leaving
//     main segment's model selection completely untouched (V2-53)!
func (e *Engine) TakeoverTask(
	ctx context.Context,
	caller model.CallerIdentity,
	taskID string,
	req model.TaskTakeoverRequest,
) (model.TaskTakeoverResponse, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.TaskTakeoverResponse{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	task, found, err := e.loadTaskAuthoritative(taskID)
	if err != nil {
		return model.TaskTakeoverResponse{}, translateStorageError(err)
	}
	if !found {
		return model.TaskTakeoverResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "task not found"}
	}
	if req.ExpectedVersion != nil && task.Version != *req.ExpectedVersion {
		return model.TaskTakeoverResponse{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "version_conflict",
			Message: fmt.Sprintf("version conflict on task %q: expected v%d, current v%d", task.ID, *req.ExpectedVersion, task.Version),
			Details: model.VersionConflictDetail{
				Object:          "task",
				TargetID:        task.ID,
				ExpectedVersion: int64(*req.ExpectedVersion),
				CurrentVersion:  int64(task.Version),
				Current:         task,
			},
		}
	}
	if task.Status == "completed" || task.Status == "cancelled" {
		return model.TaskTakeoverResponse{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "task_terminal",
			Message: fmt.Sprintf("task %q is already %s; takeover rejected", task.ID, task.Status),
		}
	}

	var priorAttempt *model.TaskAttempt
	if task.ActiveAttemptID != "" {
		if att, ok, aErr := e.store.GetTaskAttempt(task.ActiveAttemptID); aErr == nil && ok {
			cp := att
			priorAttempt = &cp
		}
	}

	// Gate 1 (V2-12, V2-55, V2-67): Block concurrent takeover when any pending external write
	// is still unverified OR old local write process is not confirmed stopped OR worktree lease is unverified!
	var writeBlocks []string
	for _, op := range task.PendingOps {
		if blocked, code := op.BlocksTakeover(); blocked {
			writeBlocks = append(writeBlocks, fmt.Sprintf("%s (op=%s, target=%s)", code, op.OpID, op.TargetRef))
		}
	}
	if priorAttempt != nil && priorAttempt.LocalProcessActive && !priorAttempt.LocalProcessStopped {
		writeBlocks = append(writeBlocks, fmt.Sprintf("old_local_write_not_stopped (attempt=%s)", priorAttempt.ID))
	}
	if task.Workspace != "" {
		if ws, okWS, wErr := e.store.GetWorkspace(task.Workspace); wErr == nil && okWS &&
			ws.WriteLease != nil && ws.WriteLease.Status == model.WorktreeLeaseNeedsVerification {
			writeBlocks = append(writeBlocks, fmt.Sprintf("worktree_lease_unverified (workspace=%s)", ws.ID))
		}
	}
	if len(writeBlocks) > 0 {
		reason := "takeover blocked pending write verification: " + strings.Join(writeBlocks, "; ")
		parkedTask, _, _ := e.store.UpdateTaskAndAttemptAtomic(task.ID, "", nil, caller.SourceLabel(), func(t *model.ManagedTask, _ *model.TaskAttempt) error {
			t.NeedsVerification = true
			t.VerificationReason = writeBlocks[0]
			t.Status = "needs_verification"
			t.WaitingReason = reason
			return nil
		})
		if parkedTask.ID != "" {
			task = parkedTask
			e.syncTaskCache(task)
			e.broadcastTaskChanged(task)
		}
		return model.TaskTakeoverResponse{
			TakenOver:       false,
			Blocked:         true,
			WaitingReason:   reason,
			BlockingReasons: writeBlocks,
			Task:            task,
			PreviousAttempt: priorAttempt,
			ReusedArtifacts: slices.Clone(task.ReusedArtifacts),
		}, nil
	}

	// Gate 2 (V2-53, V2-54): Assemble candidate list and apply Core's hard policy filter FIRST.
	candidates := slices.Clone(req.CandidateCombos)
	if req.TargetHarness != "" && strings.TrimSpace(req.TargetModel) != "" {
		explicit := model.HarnessModelCombo{Harness: req.TargetHarness, Model: strings.TrimSpace(req.TargetModel)}
		hasExplicit := false
		for _, c := range candidates {
			if strings.EqualFold(string(c.Harness), string(explicit.Harness)) && strings.TrimSpace(c.Model) == explicit.Model {
				hasExplicit = true
				break
			}
		}
		if !hasExplicit {
			candidates = append([]model.HarnessModelCombo{explicit}, candidates...)
		}
	}
	if len(candidates) == 0 {
		// Discover configured/probed harness models as candidate pool for Dot to inspect
		// (NEVER as an automatic fallback chain — Dot must judge!).
		candidates = e.discoverPolicyCandidates()
	}

	agreements, _ := e.store.ListAgreements(false)
	eligible, evals := e.EvaluateTakeoverCandidates(task, candidates, agreements)

	// Gate 3 (V2-54): Check Dot judge availability FIRST (no automatic fallback chain!).
	judgeExplicitlyAvailable := req.JudgeAvailable != nil && *req.JudgeAvailable
	judgeExplicitlyUnavailable := req.JudgeAvailable != nil && !*req.JudgeAvailable
	judge := e.getDotTakeoverJudge()
	cfg := e.getConfig()
	mainAvail, mainAvailReason, hasMainAvail := e.GetHarnessAvailability(string(cfg.Harness.Kind))
	mainJudgeUnavailable := hasMainAvail && (mainAvail == model.AvailabilityQuotaExhausted ||
		mainAvail == model.AvailabilityUnauthenticated ||
		mainAvail == model.AvailabilityUnreachable ||
		mainAvail == model.AvailabilityNotInstalled ||
		mainAvail == model.AvailabilityPolicyBlocked)
	isExplicitTarget := req.TargetHarness != "" && strings.TrimSpace(req.TargetModel) != ""

	if judgeExplicitlyUnavailable ||
		(!judgeExplicitlyAvailable && !isExplicitTarget && mainJudgeUnavailable) ||
		(judge == nil && !isExplicitTarget) {
		waitMsg := "judge_unavailable: Dot (main agent) is unavailable to judge takeover; preserving state with no automatic fallback chain"
		if mainJudgeUnavailable && mainAvailReason != "" {
			waitMsg = fmt.Sprintf("judge_unavailable: main agent (%s) is %s (%s); waiting for Dot or master", cfg.Harness.Kind, mainAvail, mainAvailReason)
		}
		parkedTask, _, _ := e.store.UpdateTaskAndAttemptAtomic(task.ID, "", nil, caller.SourceLabel(), func(t *model.ManagedTask, a *model.TaskAttempt) error {
			t.Status = "waiting_judge"
			t.WaitingReason = waitMsg
			if a != nil && !a.Status.IsTerminal() {
				a.Status = model.AttemptStatusWaitingJudge
			}
			return nil
		})
		if parkedTask.ID != "" {
			task = parkedTask
			e.syncTaskCache(task)
			e.broadcastTaskChanged(task)
		}
		return model.TaskTakeoverResponse{
			TakenOver:        false,
			Waiting:          true,
			WaitingReason:    waitMsg,
			Task:             task,
			PreviousAttempt:  priorAttempt,
			ReusedArtifacts:  slices.Clone(task.ReusedArtifacts),
			CandidateResults: evals,
		}, nil
	}

	if len(eligible) == 0 {
		var denyReasons []string
		for _, ev := range evals {
			if !ev.Eligible {
				denyReasons = append(denyReasons, fmt.Sprintf("%s/%s: %s (%s)", ev.Harness, ev.Model, ev.Code, ev.Reason))
			}
		}
		waitMsg := "no_eligible_combo: no candidate satisfies hard policy/cost/data-scope/autonomous constraints"
		if len(denyReasons) > 0 {
			waitMsg += " (" + strings.Join(denyReasons, "; ") + ")"
		}
		parkedTask, _, _ := e.store.UpdateTaskAndAttemptAtomic(task.ID, "", nil, caller.SourceLabel(), func(t *model.ManagedTask, _ *model.TaskAttempt) error {
			t.Status = "blocked"
			t.WaitingReason = waitMsg
			return nil
		})
		if parkedTask.ID != "" {
			task = parkedTask
			e.syncTaskCache(task)
			e.broadcastTaskChanged(task)
		}
		return model.TaskTakeoverResponse{
			TakenOver:        false,
			Blocked:          true,
			WaitingReason:    waitMsg,
			BlockingReasons:  denyReasons,
			Task:             task,
			PreviousAttempt:  priorAttempt,
			ReusedArtifacts:  slices.Clone(task.ReusedArtifacts),
			CandidateResults: evals,
		}, nil
	}

	// Gate 4 (V2-53, V2-54): Obtain Dot's explicit selection among eligible candidates.
	var selectedHarness model.HarnessKind
	var selectedModel string
	var judgmentReason string

	if judge != nil {
		decision, jErr := judge.JudgeTakeover(ctx, DotTakeoverJudgmentInput{
			Task:            task,
			PriorAttempt:    priorAttempt,
			Reason:          req.Reason,
			Agreements:      agreements,
			EligibleCombos:  eligible,
			AllEvaluations:  evals,
			ReusedArtifacts: slices.Clone(task.ReusedArtifacts),
			MainHarness:     cfg.Harness.Kind,
			MainModel:       cfg.Harness.Model,
		})
		if jErr != nil || !decision.Proceed {
			waitMsg := strings.TrimSpace(decision.WaitingReason)
			if jErr != nil {
				waitMsg = "judge_unavailable: " + sanitizeTaskError(jErr.Error())
			}
			if waitMsg == "" {
				waitMsg = "dot_deferred_takeover: waiting for further evidence or master decision"
			}
			parkedTask, _, _ := e.store.UpdateTaskAndAttemptAtomic(task.ID, "", nil, caller.SourceLabel(), func(t *model.ManagedTask, a *model.TaskAttempt) error {
				t.Status = "waiting_judge"
				t.WaitingReason = waitMsg
				if a != nil && !a.Status.IsTerminal() {
					a.Status = model.AttemptStatusWaitingJudge
				}
				return nil
			})
			if parkedTask.ID != "" {
				task = parkedTask
				e.syncTaskCache(task)
				e.broadcastTaskChanged(task)
			}
			return model.TaskTakeoverResponse{
				TakenOver:        false,
				Waiting:          true,
				WaitingReason:    waitMsg,
				Task:             task,
				PreviousAttempt:  priorAttempt,
				ReusedArtifacts:  slices.Clone(task.ReusedArtifacts),
				CandidateResults: evals,
			}, nil
		}
		selectedHarness = decision.Harness
		selectedModel = strings.TrimSpace(decision.Model)
		judgmentReason = strings.TrimSpace(decision.Reason)
	} else {
		// Explicit target provided by Dot (main segment caller) or owner via managed action.
		selectedHarness = req.TargetHarness
		selectedModel = strings.TrimSpace(req.TargetModel)
		judgmentReason = firstNonEmptyString(req.Reason, "explicit_dot_selection")
	}

	// Defense in depth: re-verify Dot's selected combo against Core's hard policy!
	recheckEligible, recheckEvals := e.EvaluateTakeoverCandidates(task, []model.HarnessModelCombo{{Harness: selectedHarness, Model: selectedModel}}, agreements)
	if len(recheckEligible) == 0 {
		reason := "selected combo rejected by Core hard policy"
		if len(recheckEvals) > 0 {
			reason = fmt.Sprintf("%s/%s rejected by Core hard policy (%s: %s)", selectedHarness, selectedModel, recheckEvals[0].Code, recheckEvals[0].Reason)
		}
		return model.TaskTakeoverResponse{
			TakenOver:        false,
			Blocked:          true,
			WaitingReason:    reason,
			BlockingReasons:  []string{reason},
			Task:             task,
			PreviousAttempt:  priorAttempt,
			ReusedArtifacts:  slices.Clone(task.ReusedArtifacts),
			CandidateResults: evals,
		}, &ActionExecError{Status: http.StatusForbidden, Code: "takeover_policy_denied", Message: reason}
	}

	// Gate 5 (V2-56): Pre-takeover working-copy, branch, diff, permissions, tools, and login verification.
	targetWT := firstNonEmptyString(strings.TrimSpace(req.WorktreePath), task.WorktreePath)
	envRes := e.VerifyTakeoverEnvironment(ctx, task, priorAttempt, selectedHarness, targetWT, req.LoginEnvFingerprint, req.EnvCheck)
	if !envRes.Passed {
		parkedTask, _, _ := e.store.UpdateTaskAndAttemptAtomic(task.ID, "", nil, caller.SourceLabel(), func(t *model.ManagedTask, _ *model.TaskAttempt) error {
			t.Status = "blocked"
			t.WaitingReason = envRes.Summary
			return nil
		})
		if parkedTask.ID != "" {
			task = parkedTask
			e.syncTaskCache(task)
			e.broadcastTaskChanged(task)
		}
		return model.TaskTakeoverResponse{
			TakenOver:        false,
			Blocked:          true,
			WaitingReason:    envRes.Summary,
			BlockingReasons:  envRes.BlockingReasons,
			Task:             task,
			PreviousAttempt:  priorAttempt,
			SelectedHarness:  selectedHarness,
			SelectedModel:    selectedModel,
			JudgmentReason:   judgmentReason,
			ReusedArtifacts:  slices.Clone(task.ReusedArtifacts),
			EnvCheck:         &envRes,
			CandidateResults: evals,
		}, nil
	}

	// Step 6 (V2-53): Seal old segment B1 via core-checkpoint (ZERO calls to old/exhausted model!)
	// and revoke all old attempt credentials so stale callbacks/writes are fenced out immediately.
	oldSegID := strings.TrimSpace(task.SegmentID)
	handoffRef := ""
	oldHandoffSummary := ""
	if oldSegID != "" {
		handoffRef = e.sealSegmentCheckpointQuietly(oldSegID, fmt.Sprintf("cross_harness_takeover_to_%s/%s: %s", selectedHarness, selectedModel, judgmentReason))
		if sealedNode, okOld, sErr := e.store.GetSegmentNode(oldSegID); sErr == nil && okOld && sealedNode.Handoff != nil {
			oldHandoffSummary = sealedNode.Handoff.Summary
		}
		_ = e.store.ReleaseWorktreeLeasesForSegment(oldSegID, "sealed_for_takeover")
	}

	// Step 7 (V2-53): Fork new cross-harness segment B2 from B1 (or main if no prior segment),
	// preserving TaskID, AnchorMasterMsgID, AcceptanceCriteria, B1 factual checkpoint, and reused PR refs.
	// CRITICAL: Main segment's model selection (cfg.Harness and main SegmentNode) is NEVER modified!
	briefParts := []string{
		fmt.Sprintf("Cross-harness takeover for task %s (%s) onto %s/%s.", task.ID, task.Title, selectedHarness, selectedModel),
	}
	if task.AnchorMasterMsgID != "" {
		briefParts = append(briefParts, "Anchor master message: "+task.AnchorMasterMsgID)
	}
	if len(task.AcceptanceCriteria) > 0 {
		briefParts = append(briefParts, "Acceptance criteria: "+strings.Join(task.AcceptanceCriteria, "; "))
	}
	if oldHandoffSummary != "" {
		briefParts = append(briefParts, "Prior factual checkpoint: "+oldHandoffSummary)
	}
	if len(task.ReusedArtifacts) > 0 {
		briefParts = append(briefParts, "Reuse existing verified artifacts (DO NOT recreate): "+strings.Join(task.ReusedArtifacts, ", "))
	}
	if judgmentReason != "" {
		briefParts = append(briefParts, "Takeover reason: "+judgmentReason)
	}

	parentForFork := oldSegID
	if parentForFork == "" {
		parentForFork = "main"
	}
	forkBranchRef := fmt.Sprintf("task/%s-att-%d", task.ID, task.AttemptCount+1)
	forkReq := model.SegmentForkRequest{
		ParentSegmentID:   parentForFork,
		BranchRef:         forkBranchRef,
		Role:              model.SegmentRoleTask,
		AnchorMasterMsgID: task.AnchorMasterMsgID,
		Brief:             strings.Join(briefParts, "\n"),
		WorkspaceID:       task.Workspace,
		WorkspaceDir:      firstNonEmptyString(targetWT, task.WorktreePath),
		TaskID:            task.ID,
		Harness:           selectedHarness,
		Model:             selectedModel,
		Constraints:       task.ModelConstraints,
	}

	// Execute fork to create the isolated segment node, Markdown doc, anchor brief, and fresh
	// scoped attempt credential without touching main's model selection.
	forkResp, _, fErr := e.ForkSegmentWithGrant(ctx, caller, forkReq)
	if fErr != nil {
		return model.TaskTakeoverResponse{
			TakenOver:        false,
			Blocked:          true,
			WaitingReason:    fErr.Message,
			BlockingReasons:  []string{fErr.Code + ": " + fErr.Message},
			Task:             task,
			PreviousAttempt:  priorAttempt,
			SelectedHarness:  selectedHarness,
			SelectedModel:    selectedModel,
			CandidateResults: evals,
		}, fErr
	}

	// Step 8: Create new TaskAttempt bound to B2, bumping monotonic Epoch so old attempt is fenced out!
	effLoginFP := strings.TrimSpace(req.LoginEnvFingerprint)
	if effLoginFP == "" && req.EnvCheck != nil {
		effLoginFP = strings.TrimSpace(req.EnvCheck.LoginEnvFingerprint)
	}
	if effLoginFP == "" {
		if pol, ok := e.GetHarnessPolicy(string(selectedHarness)); ok {
			effLoginFP = strings.TrimSpace(pol.LoginEnvFingerprint)
		}
	}

	newAttemptIn := model.TaskAttempt{
		SegmentID:           forkResp.Segment.SegmentID,
		ParentSegmentID:     oldSegID,
		BranchRef:           forkResp.Branch.Ref,
		Harness:             selectedHarness,
		Model:               selectedModel,
		WorktreePath:        firstNonEmptyString(targetWT, forkResp.Segment.WorkspaceDir),
		LoginEnvFingerprint: effLoginFP,
		Status:              model.AttemptStatusActive,
		MaxRetries:          storage.DefaultTaskMaxRetries,
		HandoffRef:          handoffRef,
		ArtifactRefs:        slices.Clone(task.ReusedArtifacts),
	}
	updatedTask, newAtt, cErr := e.store.CreateTaskAttemptAtomic(
		task.ID,
		newAttemptIn,
		model.AttemptStatusSealedTakeover,
		nil,
		"dot:takeover",
	)
	if cErr != nil {
		// Clean up newly forked segment & its credentials if attempt persistence failed.
		_ = e.sealSegmentCheckpointQuietly(forkResp.Segment.SegmentID, "takeover_attempt_commit_failed")
		return model.TaskTakeoverResponse{}, translateStorageError(cErr)
	}
	e.syncTaskCache(updatedTask)
	e.broadcastTaskChanged(updatedTask)

	var refreshedPrior *model.TaskAttempt
	if priorAttempt != nil {
		if pa, ok, _ := e.store.GetTaskAttempt(priorAttempt.ID); ok {
			refreshedPrior = &pa
		}
	}
	segCopy := forkResp.Segment
	brCopy := forkResp.Branch
	newAttCopy := newAtt

	return model.TaskTakeoverResponse{
		TakenOver:        true,
		Task:             updatedTask,
		PreviousAttempt:  refreshedPrior,
		NewAttempt:       &newAttCopy,
		SealedSegmentID:  oldSegID,
		NewSegment:       &segCopy,
		Branch:           &brCopy,
		SelectedHarness:  selectedHarness,
		SelectedModel:    selectedModel,
		JudgmentReason:   judgmentReason,
		ReusedArtifacts:  slices.Clone(updatedTask.ReusedArtifacts),
		EnvCheck:         &envRes,
		CandidateResults: evals,
	}, nil
}

// CompleteTaskAttemptAndMerge seals the active takeover/fork segment B2, dynamically merges
// [handoff:B2] into the current HEAD(main) (or targetRef), and completes task T ONCE (V2-53, V2-67).
// Late completion calls from sealed/old attempts are rejected cleanly without double merge or notification.
func (e *Engine) CompleteTaskAttemptAndMerge(
	ctx context.Context,
	caller model.CallerIdentity,
	taskID string,
	attemptID string,
	epoch uint64,
	targetRef string,
	summary string,
	artifacts []string,
) (model.ManagedTask, *model.SegmentMergeResponse, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ManagedTask{}, nil, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	task, found, err := e.loadTaskAuthoritative(taskID)
	if err != nil {
		return model.ManagedTask{}, nil, translateStorageError(err)
	}
	if !found {
		return model.ManagedTask{}, nil, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "task not found"}
	}

	// Fence stale/old attempts or already-completed tasks BEFORE sealing or merging!
	if task.Status == "completed" || task.Status == "cancelled" ||
		(task.ActiveAttemptID != "" && strings.TrimSpace(attemptID) != task.ActiveAttemptID) ||
		(task.ActiveEpoch > 0 && epoch != task.ActiveEpoch) {
		saved, _ := e.store.RecordStaleReceiptAtomic(task.ID, model.StaleReceiptRecord{
			TaskID:         task.ID,
			AttemptID:      attemptID,
			SegmentID:      task.SegmentID,
			Epoch:          epoch,
			Kind:           "complete_and_merge",
			Status:         "completed",
			Summary:        summary,
			RejectedReason: fmt.Sprintf("fenced_stale_completion (active_attempt=%s active_epoch=%d status=%s)", task.ActiveAttemptID, task.ActiveEpoch, task.Status),
			ReceivedAt:     e.now().UTC(),
		})
		if saved.ID != "" {
			e.syncTaskCache(saved)
		}
		return saved, nil, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "stale_attempt",
			Message: fmt.Sprintf("stale completion from attempt %q (epoch %d) rejected", attemptID, epoch),
		}
	}

	if task.NeedsVerification {
		return task, nil, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "task_needs_verification",
			Message: "task requires verification before completion",
		}
	}

	att, okAtt, err := e.store.GetTaskAttempt(task.ActiveAttemptID)
	if err != nil {
		return model.ManagedTask{}, nil, translateStorageError(err)
	}
	if !okAtt || att.Status.IsTerminal() {
		return task, nil, &ActionExecError{Status: http.StatusConflict, Code: "stale_attempt", Message: "active attempt is not runnable"}
	}

	// Merge all reused + new artifacts into the seal handoff.
	allArtifacts := slices.Clone(task.ReusedArtifacts)
	for _, a := range artifacts {
		a = strings.TrimSpace(a)
		if a != "" && !slices.Contains(allArtifacts, a) {
			allArtifacts = append(allArtifacts, a)
		}
	}

	var mergeResp *model.SegmentMergeResponse
	handoffRef := ""
	if att.SegmentID != "" {
		sealSummary := strings.TrimSpace(summary)
		if sealSummary == "" {
			sealSummary = fmt.Sprintf("Task %s completed by attempt %s (%s/%s).", task.ID, att.ID, att.Harness, att.Model)
		}
		if len(allArtifacts) > 0 && !strings.Contains(sealSummary, allArtifacts[0]) {
			sealSummary += " Artifacts: " + strings.Join(allArtifacts, ", ")
		}
		_, sealErr := e.SealSegmentWithHandoffRequest(ctx, caller, model.SegmentSealRequest{
			SegmentID: att.SegmentID,
			Summary:   sealSummary,
			Artifacts: allArtifacts,
			Force:     true,
		}, "task_completed", false)
		if sealErr != nil && sealErr.Code != "segment_sealed" {
			return model.ManagedTask{}, nil, sealErr
		}
		handoffRef = "handoff:" + att.SegmentID

		dstRef := strings.TrimSpace(targetRef)
		if dstRef == "" {
			dstRef = "main"
		}
		mResp, mErr := e.MergeSegmentDynamic(ctx, caller, model.SegmentMergeRequest{
			SourceSegmentID: att.SegmentID,
			TargetRef:       dstRef,
			Summary:         sealSummary,
		})
		if mErr != nil {
			return model.ManagedTask{}, nil, mErr
		}
		mergeResp = &mResp
	}

	now := e.now().UTC()
	updatedTask, _, uErr := e.store.UpdateTaskAndAttemptAtomic(task.ID, att.ID, nil, caller.SourceLabel(), func(t *model.ManagedTask, a *model.TaskAttempt) error {
		if t.Status == "completed" || t.Status == "cancelled" {
			return storage.ErrTaskTerminal
		}
		t.Status = "completed"
		t.WaitingReason = ""
		t.CompletionNotified = true
		t.ReusedArtifacts = allArtifacts
		if strings.TrimSpace(summary) != "" {
			t.Evidence = strings.TrimSpace(summary)
		}
		if handoffRef != "" {
			t.HandoffRef = handoffRef
		}
		if a != nil {
			a.Status = model.AttemptStatusCompleted
			a.HandoffRef = handoffRef
			a.ArtifactRefs = allArtifacts
			a.FinishedAt = now
		}
		return nil
	})
	if uErr != nil {
		return model.ManagedTask{}, mergeResp, translateStorageError(uErr)
	}
	e.revokeTaskSegmentCredentials(updatedTask.ID)
	e.syncTaskCache(updatedTask)
	e.broadcastTaskChanged(updatedTask)
	return updatedTask, mergeResp, nil
}

func (e *Engine) discoverPolicyCandidates() []model.HarnessModelCombo {
	cfg := e.getConfig()
	out := make([]model.HarnessModelCombo, 0)
	seen := make(map[string]bool)
	for hID, pol := range cfg.HarnessPolicies {
		for mid, rule := range pol.Models {
			key := strings.ToLower(hID) + "|" + mid
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, model.HarnessModelCombo{
				Harness:     model.HarnessKind(hID),
				Model:       mid,
				DisplayName: rule.DisplayName,
			})
		}
	}
	return out
}
