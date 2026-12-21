package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

// ExternalTaskState is the authoritative status returned by querying a remote workflow (V2-13).
type ExternalTaskState struct {
	RemoteStatus string
	RemoteSeq    uint64
	Evidence     string
	Offline      bool
	ResultRef    string
}

// ExternalCancelResult reports the outcome of sending a remote cancellation request (V2-13).
type ExternalCancelResult struct {
	ConfirmedCancelled bool
	AlreadyCompleted   bool
	RemoteStatus       string
	RemoteSeq          uint64
	Offline            bool
	Uncertain          bool
	Evidence           string
}

// ExternalTaskClient abstracts remote workflow query and cancellation endpoints (e.g., A/42, B/42)
// so Core strictly routes actions to the exact bound (connection, account, remote_id) (tasks.md §1, V2-13).
type ExternalTaskClient interface {
	QueryExternalTask(ctx context.Context, ref model.ExternalTaskRef) (ExternalTaskState, error)
	CancelExternalTask(ctx context.Context, ref model.ExternalTaskRef) (ExternalCancelResult, error)
}

// ExternalWriteVerifyResult reports the remote verification state of a pending external write (V2-12, V2-55, V2-67).
type ExternalWriteVerifyResult struct {
	Status    model.PendingOpStatus // verified_created | verified_not_created | dispatched_unverified
	ResultRef string                // e.g. existing PR URL/number when already created
	Evidence  string
}

// ExternalWriteVerifier checks remote truth before replaying or handing off an unknown external write.
type ExternalWriteVerifier interface {
	VerifyExternalWrite(ctx context.Context, op model.PendingExternalOp) (ExternalWriteVerifyResult, error)
}

// DotTakeoverJudgmentInput carries verified failure evidence, standing agreements, and
// Core-filtered eligible candidates to Dot for cross-harness takeover judgment (D121, V2-53, V2-54).
type DotTakeoverJudgmentInput struct {
	Task            model.ManagedTask
	PriorAttempt    *model.TaskAttempt
	Reason          string
	Agreements      []model.Agreement
	EligibleCombos  []model.HarnessModelCombo
	AllEvaluations  []model.TakeoverCandidateEvaluation
	ReusedArtifacts []string
	MainHarness     model.HarnessKind
	MainModel       string
}

// DotTakeoverDecision is Dot's explicit choice among eligible combos (or decision to wait/hold).
type DotTakeoverDecision struct {
	Proceed       bool
	Harness       model.HarnessKind
	Model         string
	Reason        string
	WaitingReason string
}

// DotTakeoverJudge evaluates eligible takeover candidates using standing agreements and evidence.
// Core NEVER falls back to an automatic global fallback chain when no judge is available (V2-54).
type DotTakeoverJudge interface {
	JudgeTakeover(ctx context.Context, in DotTakeoverJudgmentInput) (DotTakeoverDecision, error)
}

// TakeoverEnvInspector inspects the target repository, worktree, permissions, tools, and login
// environment before launching a takeover attempt (V2-56).
type TakeoverEnvInspector interface {
	InspectTakeoverEnv(
		ctx context.Context,
		task model.ManagedTask,
		priorAttempt *model.TaskAttempt,
		targetWorktree string,
		targetHarness model.HarnessKind,
		targetLoginFP string,
	) (model.TakeoverEnvSnapshot, error)
}

// ExternalTaskEvent models an inbound remote progress/completion/cancellation callback (V2-13).
type ExternalTaskEvent struct {
	EventID   string
	RemoteSeq uint64
	Status    string // "in_progress" | "completed" | "cancelled" | "failed"
	Summary   string
	Evidence  string
	ResultRef string
}

// AttemptCallback models an inbound progress/completion/write receipt from a task attempt (V2-53, V2-67).
type AttemptCallback struct {
	CallbackID       string
	Kind             string // "progress" | "completion" | "write_result" | "merge_notify"
	Status           string
	ProgressNote     string
	Evidence         string
	ArtifactRef      string
	TriggersExternal bool
}

// AttemptCallbackResult reports whether a callback was accepted or fenced out as stale evidence.
type AttemptCallbackResult struct {
	Accepted       bool
	Stale          bool
	RejectedReason string
	Notified       bool
	Task           model.ManagedTask
}

// SetExternalTaskClient installs or replaces the remote workflow client hook.
func (e *Engine) SetExternalTaskClient(c ExternalTaskClient) {
	e.p210Mu.Lock()
	e.extTaskClient = c
	e.p210Mu.Unlock()
}

// SetExternalWriteVerifier installs or replaces the remote write verifier hook.
func (e *Engine) SetExternalWriteVerifier(v ExternalWriteVerifier) {
	e.p210Mu.Lock()
	e.extWriteVerifier = v
	e.p210Mu.Unlock()
}

// SetDotTakeoverJudge installs or replaces Dot's takeover judge hook.
func (e *Engine) SetDotTakeoverJudge(j DotTakeoverJudge) {
	e.p210Mu.Lock()
	e.takeoverJudge = j
	e.p210Mu.Unlock()
}

// SetTakeoverEnvInspector installs or replaces the pre-takeover environment inspector hook.
func (e *Engine) SetTakeoverEnvInspector(ins TakeoverEnvInspector) {
	e.p210Mu.Lock()
	e.takeoverEnvInspector = ins
	e.p210Mu.Unlock()
}

func (e *Engine) getExternalTaskClient() ExternalTaskClient {
	e.p210Mu.RLock()
	defer e.p210Mu.RUnlock()
	return e.extTaskClient
}

func (e *Engine) getExternalWriteVerifier() ExternalWriteVerifier {
	e.p210Mu.RLock()
	defer e.p210Mu.RUnlock()
	return e.extWriteVerifier
}

func (e *Engine) getDotTakeoverJudge() DotTakeoverJudge {
	e.p210Mu.RLock()
	defer e.p210Mu.RUnlock()
	return e.takeoverJudge
}

func (e *Engine) getTakeoverEnvInspector() TakeoverEnvInspector {
	e.p210Mu.RLock()
	defer e.p210Mu.RUnlock()
	return e.takeoverEnvInspector
}

// --- Error Classification & Bounded Safe Retry Reflex (handoff.md §3, V2-52) ---

// ClassifyTaskFailure classifies an attempt failure into a deterministic FailureClass and
// reflex FailureDisposition (handoff.md §3, V2-52):
//   - Owner cancellation & permission/policy denial ALWAYS stop immediately (no retry, no harness switch).
//   - Dispatched/in-flight write errors ALWAYS stop for verification (no blind retry).
//   - Quota exhaustion & auth expiry stop original-combo retry and report once.
//   - Only clearly unaccepted temporary errors (or short bounded rate limits) retry on the ORIGINAL combo.
func ClassifyTaskFailure(
	err error,
	dispatched bool,
	explicitCancel bool,
	retryAfter time.Duration,
) (model.FailureClass, model.FailureDisposition, time.Duration, string) {
	if explicitCancel || errors.Is(err, context.Canceled) {
		msg := "cancelled by master"
		if err != nil && strings.TrimSpace(err.Error()) != "" {
			msg = sanitizeTaskError(err.Error())
		}
		return model.FailureOwnerCancelled, model.DispositionStopTerminal, 0, msg
	}

	raw := ""
	if err != nil {
		raw = strings.TrimSpace(err.Error())
	}
	sanitized := sanitizeTaskError(raw)
	lower := strings.ToLower(raw)

	// Permission / policy denial stops immediately and must never be bypassed by retry or harness switching.
	if errors.Is(err, ErrModelPolicyBlocked) ||
		errors.Is(err, ErrModelAutonomousForbidden) ||
		strings.Contains(lower, "permission denied") ||
		strings.Contains(lower, "policy_blocked") ||
		strings.Contains(lower, "policy denied") ||
		strings.Contains(lower, "forbidden") ||
		strings.Contains(lower, "403") ||
		strings.Contains(lower, "access denied") {
		return model.FailurePermissionDenied, model.DispositionStopTerminal, 0, sanitized
	}

	// Quota exhaustion stops original-combo retries and reports once.
	if errors.Is(err, ErrQuotaExhausted) ||
		strings.Contains(lower, "quota") ||
		strings.Contains(lower, "insufficient_quota") ||
		strings.Contains(lower, "credit") ||
		strings.Contains(lower, "billing") ||
		strings.Contains(lower, "usage limit") {
		return model.FailureQuotaExhausted, model.DispositionStopReportOnce, 0, sanitized
	}

	// Dispatched write / tool side-effect disconnect MUST preserve ref and verify remote/local truth first.
	if dispatched {
		return model.FailureUnknownOutcomeWrite, model.DispositionWaitAndVerify, 0, sanitized
	}

	// Auth/login expiry stops retrying and reports affected scope.
	if strings.Contains(lower, "unauthorized") ||
		strings.Contains(lower, "unauthenticated") ||
		strings.Contains(lower, "not logged in") ||
		strings.Contains(lower, "login expired") ||
		strings.Contains(lower, "invalid api key") ||
		strings.Contains(lower, "401") {
		return model.FailureAuthExpired, model.DispositionStopReportOnce, 0, sanitized
	}

	// Invalid model / unsupported param / context overflow -> never silently switch models.
	if errors.Is(err, ErrModelVerificationFailed) ||
		strings.Contains(lower, "model not found") ||
		strings.Contains(lower, "unsupported parameter") ||
		strings.Contains(lower, "context length") ||
		strings.Contains(lower, "context_length_exceeded") ||
		strings.Contains(lower, "invalid_request_error") {
		return model.FailureModelParamInvalid, model.DispositionRefreshOrRotate, 0, sanitized
	}

	// Short-term rate limit -> respect explicit retry-after on original combo only.
	if strings.Contains(lower, "rate_limit") ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "429") {
		wait := retryAfter
		if wait <= 0 {
			wait = 5 * time.Second
		}
		return model.FailureRateLimited, model.DispositionRetryOriginal, wait, sanitized
	}

	// Clearly unaccepted temporary infrastructure / startup / transient disconnect errors ->
	// safe bounded retry on the ORIGINAL (harness, model) combo only.
	if errors.Is(err, ErrDriverUnavailable) ||
		errors.Is(err, context.DeadlineExceeded) ||
		strings.Contains(lower, "temporary") ||
		strings.Contains(lower, "temporarily unavailable") ||
		strings.Contains(lower, "503") ||
		strings.Contains(lower, "502") ||
		strings.Contains(lower, "504") ||
		strings.Contains(lower, "connection refused") ||
		strings.Contains(lower, "connection reset") ||
		strings.Contains(lower, "dial tcp") ||
		strings.Contains(lower, "eof") ||
		strings.Contains(lower, "timeout") ||
		strings.Contains(lower, "startup failed") ||
		strings.Contains(lower, "unaccepted") {
		wait := retryAfter
		if wait <= 0 {
			wait = 2 * time.Second
		}
		return model.FailureTemporaryUnaccepted, model.DispositionRetryOriginal, wait, sanitized
	}

	return model.FailureUnknown, model.DispositionStopReportOnce, 0, sanitized
}

func sanitizeTaskError(msg string) string {
	s := strings.TrimSpace(msg)
	if s == "" {
		return "unknown error"
	}
	// Strip obvious bearer/API key fragments so secrets never leak into checkpoints/events.
	for _, marker := range []string{"Bearer ", "sk-", "doro_", "seg_"} {
		if idx := strings.Index(s, marker); idx >= 0 {
			end := idx + len(marker)
			for end < len(s) && s[end] != ' ' && s[end] != '"' && s[end] != '\'' && s[end] != '\n' {
				end++
			}
			s = s[:idx] + model.RedactedSecretValue + s[end:]
		}
	}
	return s
}

func computeRetryBackoff(retryCount int, base time.Duration) time.Duration {
	if base <= 0 {
		base = 2 * time.Second
	}
	if retryCount <= 1 {
		return base
	}
	mult := 1 << (retryCount - 1)
	if mult > 8 {
		mult = 8
	}
	return time.Duration(mult) * base
}

// StartTaskAttempt allocates a persisted TaskAttempt bound to a segment, harness, model,
// worktree, and login fingerprint without implicitly reusing another attempt's state.
func (e *Engine) StartTaskAttempt(
	caller model.CallerIdentity,
	taskID string,
	attempt model.TaskAttempt,
	expectedVersion *int,
) (model.ManagedTask, model.TaskAttempt, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ManagedTask{}, model.TaskAttempt{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	task, att, err := e.store.CreateTaskAttemptAtomic(taskID, attempt, model.AttemptStatusSuperseded, expectedVersion, caller.SourceLabel())
	if err != nil {
		return model.ManagedTask{}, model.TaskAttempt{}, translateStorageError(err)
	}
	e.syncTaskCache(task)
	e.broadcastTaskChanged(task)
	return task, att, nil
}

// HandleTaskAttemptFailure executes Core's bounded safe retry reflex for a task attempt (V2-52):
//   - Persists retry counts in bbolt so restarting Core NEVER resets retry counters.
//   - Retries ONLY on the original (harness, model) combo and NEVER switches harnesses during retry.
//   - Immediately stops on owner cancellation or permission/policy denial.
//   - Reports quota exhaustion ONCE, records the failed combo, and seals with core-checkpoint.
//   - Preserves unknown-outcome writes for verification instead of blindly retrying.
func (e *Engine) HandleTaskAttemptFailure(
	ctx context.Context,
	caller model.CallerIdentity,
	taskID string,
	req model.TaskRetryRequest,
) (model.TaskRetryResponse, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.TaskRetryResponse{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	task, found, err := e.loadTaskAuthoritative(taskID)
	if err != nil {
		return model.TaskRetryResponse{}, translateStorageError(err)
	}
	if !found {
		return model.TaskRetryResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "task not found"}
	}
	if req.ExpectedVersion != nil && task.Version != *req.ExpectedVersion {
		return model.TaskRetryResponse{}, &ActionExecError{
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
		return model.TaskRetryResponse{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "task_terminal",
			Message: fmt.Sprintf("task %q is already %s and cannot be retried", task.ID, task.Status),
		}
	}

	attID := strings.TrimSpace(req.AttemptID)
	if attID == "" {
		attID = strings.TrimSpace(task.ActiveAttemptID)
	}
	var att model.TaskAttempt
	if attID != "" {
		var ok bool
		att, ok, err = e.store.GetTaskAttempt(attID)
		if err != nil {
			return model.TaskRetryResponse{}, translateStorageError(err)
		}
		if !ok {
			return model.TaskRetryResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "attempt_not_found", Message: fmt.Sprintf("attempt %q not found", attID)}
		}
		if att.TaskID != task.ID || (task.ActiveAttemptID != "" && att.ID != task.ActiveAttemptID) || att.Status.IsTerminal() {
			return model.TaskRetryResponse{}, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "stale_attempt",
				Message: fmt.Sprintf("attempt %q is no longer active for task %q", att.ID, task.ID),
			}
		}
	} else {
		// Create an implicit initial attempt when task.retry is invoked on a task without an explicit attempt yet.
		cfg := e.getConfig()
		h := firstNonEmptyHarness(task.Harness, cfg.Harness.Kind)
		m := firstNonEmptyString(task.Model, cfg.Harness.Model)
		createdTask, createdAtt, cErr := e.store.CreateTaskAttemptAtomic(task.ID, model.TaskAttempt{
			SegmentID:    task.SegmentID,
			BranchRef:    task.BranchRef,
			Harness:      h,
			Model:        m,
			WorktreePath: task.WorktreePath,
			MaxRetries:   storage.DefaultTaskMaxRetries,
		}, model.AttemptStatusSuperseded, req.ExpectedVersion, caller.SourceLabel())
		if cErr != nil {
			return model.TaskRetryResponse{}, translateStorageError(cErr)
		}
		task = createdTask
		att = createdAtt
		attID = att.ID
		req.ExpectedVersion = nil
	}

	var failureErr error
	if strings.TrimSpace(req.ErrorText) != "" {
		failureErr = errors.New(req.ErrorText)
	}
	retryAfter := time.Duration(req.RetryAfterSec) * time.Second
	fClass, disp, suggestedWait, sanitizedMsg := ClassifyTaskFailure(failureErr, req.Dispatched, req.ExplicitCancel, retryAfter)

	now := e.now().UTC()
	maxRetries := att.MaxRetries
	if maxRetries <= 0 {
		maxRetries = storage.DefaultTaskMaxRetries
	}

	// Re-check live P2-08 policy before allowing any retry on the original (harness, model) (V2-59).
	if disp == model.DispositionRetryOriginal && att.Harness != "" {
		purpose := model.CallPurposeAutonomousFork
		if task.BranchRef == "main" {
			purpose = model.CallPurposeMainChat
		}
		var grant *model.SegmentModelGrant
		if att.SegmentID != "" {
			if segNode, okSeg, sErr := e.store.GetSegmentNode(att.SegmentID); sErr == nil && okSeg {
				purpose = segmentTurnPurpose(segNode)
				grant = effectiveSegmentModelGrant(segNode)
			}
		}
		dec := e.EvaluateModelInvocation(string(att.Harness), att.Model, purpose, grant, att.SegmentID, task.ID, task.ModelConstraints)
		if !dec.Allowed {
			fClass = model.FailurePermissionDenied
			disp = model.DispositionStopTerminal
			sanitizedMsg = dec.Reason
		}
	}

	// Check whether any pending external write blocks blind retry (V2-12, V2-55).
	if disp == model.DispositionRetryOriginal {
		for _, op := range task.PendingOps {
			if blocked, reason := op.BlocksTakeover(); blocked {
				fClass = model.FailureUnknownOutcomeWrite
				disp = model.DispositionWaitAndVerify
				sanitizedMsg = fmt.Sprintf("blocked by %s (%s)", reason, op.OpID)
				break
			}
		}
	}

	var resp model.TaskRetryResponse
	resp.FailureClass = fClass
	resp.Disposition = disp
	resp.MaxRetries = maxRetries

	switch disp {
	case model.DispositionRetryOriginal:
		if att.RetryCount < maxRetries {
			nextCount := att.RetryCount + 1
			backoff := computeRetryBackoff(nextCount, suggestedWait)
			nextAt := now.Add(backoff)
			updatedTask, updatedAtt, uErr := e.store.UpdateTaskAndAttemptAtomic(task.ID, att.ID, req.ExpectedVersion, caller.SourceLabel(), func(t *model.ManagedTask, a *model.TaskAttempt) error {
				if t.Status == "completed" || t.Status == "cancelled" {
					return storage.ErrTaskTerminal
				}
				if a == nil || a.Status.IsTerminal() {
					return storage.ErrStaleAttemptEpoch
				}
				a.RetryCount = nextCount
				a.MaxRetries = maxRetries
				a.Status = model.AttemptStatusWaitingRetry
				a.NextRetryAt = nextAt
				a.CumulativeRetryMs += backoff.Milliseconds()
				a.LastErrorClass = fClass
				a.LastError = sanitizedMsg
				t.CumulativeRetries++
				t.Status = "in_progress"
				t.FailureReason = sanitizedMsg
				t.WaitingReason = fmt.Sprintf("retrying on original combo %s/%s (%d/%d)", a.Harness, a.Model, nextCount, maxRetries)
				return nil
			})
			if uErr != nil {
				return model.TaskRetryResponse{}, translateStorageError(uErr)
			}
			e.syncTaskCache(updatedTask)
			e.broadcastTaskChanged(updatedTask)
			resp.Task = updatedTask
			if updatedAtt != nil {
				resp.Attempt = *updatedAtt
			}
			resp.Retried = true
			resp.Stopped = false
			resp.RetryCount = nextCount
			resp.NextRetryAt = nextAt
			return resp, nil
		}

		// Retries exhausted on original combo -> seal segment via core-checkpoint and stop!
		handoffRef := e.sealSegmentCheckpointQuietly(att.SegmentID, fmt.Sprintf("retries_exhausted (%d/%d): %s", att.RetryCount, maxRetries, sanitizedMsg))
		updatedTask, updatedAtt, uErr := e.store.UpdateTaskAndAttemptAtomic(task.ID, att.ID, req.ExpectedVersion, caller.SourceLabel(), func(t *model.ManagedTask, a *model.TaskAttempt) error {
			if a != nil {
				a.Status = model.AttemptStatusSealedFailed
				a.LastErrorClass = fClass
				a.LastError = sanitizedMsg
				a.HandoffRef = handoffRef
				a.HandoffSource = "core-checkpoint"
				a.FailureReported = true
				a.FinishedAt = now
			}
			recordFailedCombo(t, att.Harness, att.Model, att.ID, fClass, sanitizedMsg, now)
			t.Status = "blocked"
			t.FailureReason = sanitizedMsg
			t.WaitingReason = fmt.Sprintf("retry budget exhausted (%d/%d) on %s/%s", att.RetryCount, maxRetries, att.Harness, att.Model)
			if handoffRef != "" {
				t.HandoffRef = handoffRef
			}
			return nil
		})
		if uErr != nil {
			return model.TaskRetryResponse{}, translateStorageError(uErr)
		}
		e.syncTaskCache(updatedTask)
		e.broadcastTaskChanged(updatedTask)
		resp.Task = updatedTask
		if updatedAtt != nil {
			resp.Attempt = *updatedAtt
		}
		resp.Retried = false
		resp.Stopped = true
		resp.RetryCount = att.RetryCount
		resp.HandoffRef = handoffRef
		resp.BlockingReason = updatedTask.WaitingReason
		return resp, nil

	case model.DispositionStopTerminal:
		// Owner cancellation or permission denial -> stop immediately, revoke credentials, NEVER switch harness!
		targetTaskStatus := "blocked"
		targetAttemptStatus := model.AttemptStatusSealedFailed
		sealReason := "permission_denied: " + sanitizedMsg
		if fClass == model.FailureOwnerCancelled {
			targetTaskStatus = "cancelled"
			targetAttemptStatus = model.AttemptStatusCancelled
			sealReason = "owner_cancelled: " + sanitizedMsg
		}
		handoffRef := e.sealSegmentCheckpointQuietly(att.SegmentID, sealReason)
		if e.auth != nil && att.SegmentID != "" {
			e.auth.SealSegment(att.SegmentID)
		}
		updatedTask, updatedAtt, uErr := e.store.UpdateTaskAndAttemptAtomic(task.ID, att.ID, req.ExpectedVersion, caller.SourceLabel(), func(t *model.ManagedTask, a *model.TaskAttempt) error {
			if a != nil {
				a.Status = targetAttemptStatus
				a.LastErrorClass = fClass
				a.LastError = sanitizedMsg
				a.HandoffRef = handoffRef
				a.HandoffSource = "core-checkpoint"
				a.FinishedAt = now
			}
			t.Status = targetTaskStatus
			t.FailureReason = sanitizedMsg
			t.WaitingReason = sealReason
			if handoffRef != "" {
				t.HandoffRef = handoffRef
			}
			return nil
		})
		if uErr != nil {
			return model.TaskRetryResponse{}, translateStorageError(uErr)
		}
		e.revokeTaskSegmentCredentials(updatedTask.ID)
		e.syncTaskCache(updatedTask)
		e.broadcastTaskChanged(updatedTask)
		resp.Task = updatedTask
		if updatedAtt != nil {
			resp.Attempt = *updatedAtt
		}
		resp.Retried = false
		resp.Stopped = true
		resp.RetryCount = att.RetryCount
		resp.HandoffRef = handoffRef
		resp.BlockingReason = sealReason
		return resp, nil

	case model.DispositionWaitAndVerify:
		updatedTask, updatedAtt, uErr := e.store.UpdateTaskAndAttemptAtomic(task.ID, att.ID, req.ExpectedVersion, caller.SourceLabel(), func(t *model.ManagedTask, a *model.TaskAttempt) error {
			if a != nil {
				a.Status = model.AttemptStatusWaitingVerification
				a.LastErrorClass = fClass
				a.LastError = sanitizedMsg
			}
			t.Status = "needs_verification"
			t.NeedsVerification = true
			t.VerificationReason = "unknown_outcome_write"
			t.FailureReason = sanitizedMsg
			t.WaitingReason = "external write outcome unknown; verify remote state before retry or takeover"
			return nil
		})
		if uErr != nil {
			return model.TaskRetryResponse{}, translateStorageError(uErr)
		}
		e.syncTaskCache(updatedTask)
		e.broadcastTaskChanged(updatedTask)
		resp.Task = updatedTask
		if updatedAtt != nil {
			resp.Attempt = *updatedAtt
		}
		resp.Retried = false
		resp.Stopped = true
		resp.RetryCount = att.RetryCount
		resp.BlockingReason = updatedTask.WaitingReason
		return resp, nil

	default:
		// Quota exhausted / auth expired / model invalid / unknown -> stop original-combo retry,
		// report ONCE, and seal with core-checkpoint (0 model calls).
		// Per handoff.md §3, a single model's quota error on a task fork must NOT globally mark
		// the entire harness or other models on that harness unavailable; only auth expiry marks
		// the harness login unauthenticated.
		if fClass == model.FailureAuthExpired && att.Harness != "" {
			e.RecordHarnessAvailability(string(att.Harness), model.AvailabilityUnauthenticated, sanitizedMsg)
		} else if fClass == model.FailureQuotaExhausted && att.Harness != "" {
			cfg := e.getConfig()
			if strings.EqualFold(string(att.Harness), string(cfg.Harness.Kind)) &&
				strings.TrimSpace(att.Model) == strings.TrimSpace(cfg.Harness.Model) &&
				task.BranchRef == "main" {
				e.RecordHarnessAvailability(string(att.Harness), model.AvailabilityQuotaExhausted, sanitizedMsg)
			}
		}
		reportedNow := false
		if !att.QuotaReported && !att.FailureReported {
			reportedNow = true
		}
		handoffRef := e.sealSegmentCheckpointQuietly(att.SegmentID, fmt.Sprintf("%s: %s", fClass, sanitizedMsg))
		updatedTask, updatedAtt, uErr := e.store.UpdateTaskAndAttemptAtomic(task.ID, att.ID, req.ExpectedVersion, caller.SourceLabel(), func(t *model.ManagedTask, a *model.TaskAttempt) error {
			if a != nil {
				a.Status = model.AttemptStatusSealedFailed
				a.LastErrorClass = fClass
				a.LastError = sanitizedMsg
				a.HandoffRef = handoffRef
				a.HandoffSource = "core-checkpoint"
				if fClass == model.FailureQuotaExhausted {
					a.QuotaReported = true
				}
				a.FailureReported = true
				a.FinishedAt = now
			}
			recordFailedCombo(t, att.Harness, att.Model, att.ID, fClass, sanitizedMsg, now)
			t.Status = "waiting_judge"
			t.FailureReason = sanitizedMsg
			t.WaitingReason = fmt.Sprintf("%s on %s/%s; awaiting Dot takeover judgment", fClass, att.Harness, att.Model)
			if handoffRef != "" {
				t.HandoffRef = handoffRef
			}
			return nil
		})
		if uErr != nil {
			return model.TaskRetryResponse{}, translateStorageError(uErr)
		}
		e.syncTaskCache(updatedTask)
		e.broadcastTaskChanged(updatedTask)
		resp.Task = updatedTask
		if updatedAtt != nil {
			resp.Attempt = *updatedAtt
		}
		resp.Retried = false
		resp.Stopped = true
		resp.RetryCount = att.RetryCount
		resp.ReportedOnce = reportedNow
		resp.HandoffRef = handoffRef
		resp.BlockingReason = updatedTask.WaitingReason
		return resp, nil
	}
}

func recordFailedCombo(t *model.ManagedTask, harness model.HarnessKind, modelID, attemptID string, fClass model.FailureClass, reason string, now time.Time) {
	if harness == "" && strings.TrimSpace(modelID) == "" {
		return
	}
	for i := range t.FailedCombos {
		if strings.EqualFold(string(t.FailedCombos[i].Harness), string(harness)) &&
			strings.TrimSpace(t.FailedCombos[i].Model) == strings.TrimSpace(modelID) {
			t.FailedCombos[i].AttemptID = attemptID
			t.FailedCombos[i].FailureClass = fClass
			t.FailedCombos[i].Reason = reason
			t.FailedCombos[i].FailedAt = now
			return
		}
	}
	t.FailedCombos = append(t.FailedCombos, model.FailedComboRecord{
		Harness:      harness,
		Model:        strings.TrimSpace(modelID),
		AttemptID:    attemptID,
		FailureClass: fClass,
		Reason:       reason,
		FailedAt:     now,
	})
}

func (e *Engine) sealSegmentCheckpointQuietly(segmentID, reason string) string {
	segID := strings.TrimSpace(segmentID)
	if segID == "" || e.store == nil {
		return ""
	}
	node, _, err := e.store.ResolveSegmentOrRef(segID)
	if err != nil {
		return ""
	}
	if node.IsTerminal() {
		if node.Handoff != nil {
			return "handoff:" + node.SegmentID
		}
		return ""
	}
	summary := e.BuildEvidenceCheckpointSummary(node, reason)
	handoff := model.SegmentHandoff{
		SegmentID:        node.SegmentID,
		Source:           "core-checkpoint",
		Summary:          summary,
		AgreementVersion: e.store.AgreementVersion(),
		CreatedAt:        e.now().UTC(),
	}
	if node.Checkpoint != nil && len(node.Checkpoint.PendingWriteIntents) > 0 {
		handoff.PendingRefs = slices.Clone(node.Checkpoint.PendingWriteIntents)
	}
	if e.segDocs != nil {
		_, _ = e.segDocs.WriteSegmentHandoffAndSeal(node, handoff)
	}
	sealed, _, sErr := e.store.SealSegmentAtomic(node.SegmentID, nil, handoff, true)
	if sErr == nil {
		node = sealed
	}
	e.cancelWaitTicketsForOwner("", node.SegmentID, "segment_sealed")
	_, _ = e.cancelSegmentSlotTurn(node.SegmentID)
	_ = e.closeSegmentSlot(node.SegmentID)
	if e.auth != nil {
		e.auth.SealSegment(node.SegmentID)
	}
	nodeCopy := node
	e.broadcast(model.Event{
		Kind:        model.EventSegmentChanged,
		Timestamp:   e.now().UTC(),
		BranchRef:   node.Ref,
		SegmentID:   node.SegmentID,
		WorkspaceID: node.WorkspaceID,
		Segment:     &nodeCopy,
	})
	return "handoff:" + node.SegmentID
}

// --- Unknown External Write Tracking & Verification (V2-12, V2-55, V2-67) ---

// BeginTaskExternalOp durably records a pending external write intent (e.g. create_pr)
// before execution so crashes or disconnects preserve the target and request ref and block
// duplicate writes until verified (V2-12, V2-55, V2-67).
func (e *Engine) BeginTaskExternalOp(
	caller model.CallerIdentity,
	taskID string,
	attemptID string,
	op model.PendingExternalOp,
) (model.ManagedTask, model.TaskAttempt, model.PendingExternalOp, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ManagedTask{}, model.TaskAttempt{}, model.PendingExternalOp{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	task, att, savedOp, err := e.store.BeginTaskPendingOpAtomic(taskID, attemptID, op, caller.SourceLabel())
	if err != nil {
		return model.ManagedTask{}, model.TaskAttempt{}, model.PendingExternalOp{}, translateStorageError(err)
	}
	e.syncTaskCache(task)
	e.broadcastTaskChanged(task)
	return task, att, savedOp, nil
}

// VerifyTaskExternalOp verifies an unverified external write or old local process state.
// When UseRemoteVerifier is true (or Status is omitted and an ExternalWriteVerifier is registered),
// Core queries remote state first and reuses an existing remote ref (e.g., PR#101) if created,
// or keeps the operation locked in dispatched_unverified if remote evidence is still unavailable (V2-12, V2-55, V2-67).
func (e *Engine) VerifyTaskExternalOp(
	ctx context.Context,
	caller model.CallerIdentity,
	taskID string,
	req model.TaskExternalOpVerifyRequest,
) (model.TaskExternalOpVerifyResponse, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.TaskExternalOpVerifyResponse{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	task, found, err := e.loadTaskAuthoritative(taskID)
	if err != nil {
		return model.TaskExternalOpVerifyResponse{}, translateStorageError(err)
	}
	if !found {
		return model.TaskExternalOpVerifyResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "task not found"}
	}

	// Locate target pending op before querying remote verifier.
	var targetOp *model.PendingExternalOp
	for i := range task.PendingOps {
		if req.OpID != "" && task.PendingOps[i].OpID == strings.TrimSpace(req.OpID) {
			cp := task.PendingOps[i]
			targetOp = &cp
			break
		}
		if req.OpID == "" {
			if blocked, _ := task.PendingOps[i].BlocksTakeover(); blocked {
				cp := task.PendingOps[i]
				targetOp = &cp
				break
			}
		}
	}
	if targetOp == nil {
		return model.TaskExternalOpVerifyResponse{}, &ActionExecError{
			Status:  http.StatusNotFound,
			Code:    "pending_op_not_found",
			Message: fmt.Sprintf("no matching pending external op found for task %q", task.ID),
		}
	}

	nextStatus := req.Status
	resultRef := strings.TrimSpace(req.ResultRef)
	evidence := strings.TrimSpace(req.Evidence)

	if verifier := e.getExternalWriteVerifier(); verifier != nil && (req.UseRemoteVerifier || nextStatus == "") {
		vRes, vErr := verifier.VerifyExternalWrite(ctx, *targetOp)
		if vErr != nil {
			// Remote verification failed/unreachable -> preserve dispatched_unverified without replaying!
			nextStatus = model.PendingOpDispatchedUnverified
			if evidence == "" {
				evidence = "remote verification unreachable: " + sanitizeTaskError(vErr.Error())
			}
		} else {
			if vRes.Status != "" {
				nextStatus = vRes.Status
			}
			if strings.TrimSpace(vRes.ResultRef) != "" {
				resultRef = strings.TrimSpace(vRes.ResultRef)
			}
			if strings.TrimSpace(vRes.Evidence) != "" {
				evidence = strings.TrimSpace(vRes.Evidence)
			}
		}
	}
	if nextStatus == "" {
		nextStatus = targetOp.Status
	}

	now := e.now().UTC()
	updatedTask, updatedAtt, updatedOp, rErr := e.store.ResolveTaskPendingOpAtomic(
		task.ID,
		targetOp.OpID,
		req.ExpectedVersion,
		caller.SourceLabel(),
		func(op *model.PendingExternalOp, t *model.ManagedTask, a *model.TaskAttempt) error {
			if req.LocalProcessStopped != nil {
				op.LocalProcessStopped = *req.LocalProcessStopped
				if *req.LocalProcessStopped {
					op.LocalProcessActive = false
				}
			}
			if nextStatus == model.PendingOpVerifiedNotCreated && op.LocalProcessActive && !op.LocalProcessStopped {
				// Cannot declare write safely absent while old local writer is still active/unproven stopped.
				op.Status = model.PendingOpDispatchedUnverified
				op.LastError = "old local write process not confirmed stopped"
				t.NeedsVerification = true
				t.VerificationReason = "old_local_write_not_stopped"
				if t.Status != "completed" && t.Status != "cancelled" {
					t.Status = "needs_verification"
				}
				return nil
			}
			op.Status = nextStatus
			if resultRef != "" {
				op.ResultRef = resultRef
			}
			if evidence != "" {
				op.LastError = evidence
			}
			op.VerifiedBy = caller.SourceLabel()
			op.VerifiedAt = now
			if op.Status == model.PendingOpVerifiedCreated && op.ResultRef != "" {
				if t.Evidence == "" {
					t.Evidence = "verified existing remote artifact: " + op.ResultRef
				}
			}
			if op.Status == model.PendingOpDispatchedUnverified {
				t.NeedsVerification = true
				t.VerificationReason = "unverified_external_write"
				if t.Status != "completed" && t.Status != "cancelled" {
					t.Status = "needs_verification"
				}
			}
			return nil
		},
	)
	if rErr != nil {
		return model.TaskExternalOpVerifyResponse{}, translateStorageError(rErr)
	}
	e.syncTaskCache(updatedTask)
	e.broadcastTaskChanged(updatedTask)

	stillLocked, lockReason := updatedOp.BlocksTakeover()
	opCopy := updatedOp
	return model.TaskExternalOpVerifyResponse{
		Task:        updatedTask,
		Attempt:     updatedAtt,
		Op:          &opCopy,
		ReusedRef:   updatedOp.ResultRef,
		StillLocked: stillLocked,
		Reason:      lockReason,
	}, nil
}

// ReportTaskAttemptProcessExit records that a local executor process exited unexpectedly (V2-49, V2-55).
// It NEVER assumes the task is cancelled; it marks the task, attempt, and worktree lease
// needs_verification until state is inspected.
func (e *Engine) ReportTaskAttemptProcessExit(
	taskID string,
	attemptID string,
	reason string,
) (model.ManagedTask, *model.TaskAttempt, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ManagedTask{}, nil, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	r := strings.TrimSpace(reason)
	if r == "" {
		r = "local_executor_exited"
	}
	task, att, err := e.store.UpdateTaskAndAttemptAtomic(taskID, attemptID, nil, "core:executor-exit", func(t *model.ManagedTask, a *model.TaskAttempt) error {
		if t.Status == "completed" || t.Status == "cancelled" {
			return nil
		}
		t.NeedsVerification = true
		t.VerificationReason = r
		t.Status = "needs_verification"
		t.WaitingReason = "local executor exited; verify working copy and pending writes before continuing"
		if a != nil && !a.Status.IsTerminal() {
			a.Status = model.AttemptStatusWaitingVerification
			a.LastError = r
		}
		return nil
	})
	if err != nil {
		return model.ManagedTask{}, nil, translateStorageError(err)
	}
	if task.Workspace != "" {
		_, _, _ = e.ReportLocalExecutorExit(task.Workspace, model.WorktreeLeaseExitRequest{
			SegmentID: task.SegmentID,
			AttemptID: task.ActiveAttemptID,
			Reason:    r,
		})
	}
	e.syncTaskCache(task)
	e.broadcastTaskChanged(task)
	return task, att, nil
}

// --- Epoch & Sealed-Segment Callback Fencing (V2-13, V2-53, V2-67) ---

// ProcessTaskAttemptCallback validates that an inbound progress, write, merge, or completion
// callback comes from the task's current active attempt, unsealed segment, and matching epoch.
// Any stale/late callback from an old attempt or sealed segment is fenced out and recorded
// ONLY as a read-only StaleReceiptRecord — it NEVER updates task status, triggers a second
// external write, or triggers a second completion notification (V2-53, V2-67).
func (e *Engine) ProcessTaskAttemptCallback(
	taskID string,
	attemptID string,
	segmentID string,
	epoch uint64,
	cb AttemptCallback,
) (AttemptCallbackResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return AttemptCallbackResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	in := taskCallback{task: taskID, attempt: attemptID, segment: segmentID, epoch: epoch, callback: cb}
	err := e.lifeLoop(context.Background(), &in)
	return in.result, mapContextOrActionError(err)
}

func (e *Engine) onTaskCallback(taskID, attemptID, segmentID string, epoch uint64, cb AttemptCallback) (AttemptCallbackResult, *ActionExecError) {
	task, found, err := e.loadTaskAuthoritative(taskID)
	if err != nil {
		return AttemptCallbackResult{}, translateStorageError(err)
	}
	if !found {
		return AttemptCallbackResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "task not found"}
	}

	rejectStale := func(reason string) (AttemptCallbackResult, *ActionExecError) {
		saved, sErr := e.store.RecordStaleReceiptAtomic(task.ID, model.StaleReceiptRecord{
			ReceiptID:      strings.TrimSpace(cb.CallbackID),
			TaskID:         task.ID,
			AttemptID:      strings.TrimSpace(attemptID),
			SegmentID:      strings.TrimSpace(segmentID),
			Epoch:          epoch,
			Kind:           firstNonEmptyString(cb.Kind, "callback"),
			Status:         cb.Status,
			Summary:        firstNonEmptyString(cb.ProgressNote, cb.Evidence),
			RejectedReason: reason,
			ReceivedAt:     e.now().UTC(),
		})
		if sErr != nil {
			return AttemptCallbackResult{}, translateStorageError(sErr)
		}
		e.syncTaskCache(saved)
		return AttemptCallbackResult{
			Accepted:       false,
			Stale:          true,
			RejectedReason: reason,
			Notified:       false,
			Task:           saved,
		}, nil
	}

	// 1. Check whether the sender's segment is already sealed/cancelled.
	if segID := strings.TrimSpace(segmentID); segID != "" {
		if node, okSeg, sErr := e.store.GetSegmentNode(segID); sErr == nil && okSeg && node.IsTerminal() {
			return rejectStale("segment_sealed")
		}
	}

	// 2. Check active attempt ID and monotonic epoch fencing.
	if task.ActiveAttemptID != "" && strings.TrimSpace(attemptID) != "" && strings.TrimSpace(attemptID) != task.ActiveAttemptID {
		return rejectStale(fmt.Sprintf("stale_attempt: got %s, active %s", attemptID, task.ActiveAttemptID))
	}
	if task.ActiveEpoch > 0 && epoch != task.ActiveEpoch {
		return rejectStale(fmt.Sprintf("stale_epoch: got %d, active %d", epoch, task.ActiveEpoch))
	}

	// 3. Check terminal task state (prevents duplicate completion or post-cancel overwrite).
	if task.Status == "completed" || task.Status == "cancelled" {
		return rejectStale(fmt.Sprintf("task_already_%s", task.Status))
	}

	// 4. Reject callbacks from terminal attempts.
	if strings.TrimSpace(attemptID) != "" {
		if att, okAtt, aErr := e.store.GetTaskAttempt(attemptID); aErr == nil && okAtt && att.Status.IsTerminal() {
			return rejectStale(fmt.Sprintf("attempt_terminal_%s", att.Status))
		}
	}

	notified := false
	updatedTask, _, uErr := e.store.UpdateTaskAndAttemptAtomic(task.ID, attemptID, nil, "attempt:"+attemptID, func(t *model.ManagedTask, a *model.TaskAttempt) error {
		if t.Status == "completed" || t.Status == "cancelled" {
			return storage.ErrTaskTerminal
		}
		if t.ActiveEpoch > 0 && epoch != t.ActiveEpoch {
			return storage.ErrStaleAttemptEpoch
		}
		if strings.TrimSpace(cb.ProgressNote) != "" {
			t.ProgressNote = strings.TrimSpace(cb.ProgressNote)
		}
		if strings.TrimSpace(cb.Evidence) != "" {
			t.Evidence = strings.TrimSpace(cb.Evidence)
		}
		if ref := strings.TrimSpace(cb.ArtifactRef); ref != "" {
			if !slices.Contains(t.ReusedArtifacts, ref) {
				t.ReusedArtifacts = append(t.ReusedArtifacts, ref)
			}
			if a != nil && !slices.Contains(a.ArtifactRefs, ref) {
				a.ArtifactRefs = append(a.ArtifactRefs, ref)
			}
		}
		if cb.Kind == "completion" || cb.Status == "completed" {
			if t.NeedsVerification {
				return storage.ErrTaskNeedsVerification
			}
			t.Status = "completed"
			if !t.CompletionNotified {
				t.CompletionNotified = true
				notified = true
			}
			if a != nil {
				a.Status = model.AttemptStatusCompleted
				a.FinishedAt = e.now().UTC()
			}
		}
		return nil
	})
	if uErr != nil {
		if errors.Is(uErr, storage.ErrStaleAttemptEpoch) || errors.Is(uErr, storage.ErrTaskTerminal) {
			return rejectStale(uErr.Error())
		}
		return AttemptCallbackResult{}, translateStorageError(uErr)
	}
	if updatedTask.Status == "completed" {
		e.revokeTaskSegmentCredentials(updatedTask.ID)
	}
	e.syncTaskCache(updatedTask)
	e.broadcastTaskChanged(updatedTask)
	return AttemptCallbackResult{
		Accepted: true,
		Stale:    false,
		Notified: notified,
		Task:     updatedTask,
	}, nil
}

// --- External Tasks (A/42, B/42) & Cancellation Races (tasks.md §1, §3, V2-13) ---

// CancelTaskManaged executes unified task cancellation for both internal fork tasks and
// external workflow references (e.g. A/42, B/42) (tasks.md §3, V2-13, V2-52):
//   - Verifies optimistic expected_version when supplied.
//   - For internal tasks: stops retries, cancels/seals active segment with core-checkpoint,
//     revokes attempt credentials, and marks the task cancelled.
//   - For external tasks: records cancelling intent first, dispatches cancel ONLY to that
//     task's bound ExternalTaskRef (never misrouting B -> A), preserves last confirmed state
//     and LastCheckedAt if offline, and lets an already-arrived verified completion win over
//     a racing cancel!
func (e *Engine) CancelTaskManaged(
	ctx context.Context,
	caller model.CallerIdentity,
	taskID string,
	req model.TaskCancelRequest,
) (model.ManagedTask, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ManagedTask{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	task, found, err := e.loadTaskAuthoritative(taskID)
	if err != nil {
		return model.ManagedTask{}, translateStorageError(err)
	}
	if !found {
		return model.ManagedTask{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "task not found"}
	}

	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "cancelled_by_" + caller.SourceLabel()
	}

	// Terminal guard: if already completed, a cancel request MUST NOT overwrite verified completion (V2-13)!
	if task.Status == "completed" {
		return model.ManagedTask{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "task_already_completed",
			Message: fmt.Sprintf("task %q already completed; cancellation rejected to preserve verified terminal state", task.ID),
			Details: task,
		}
	}
	if task.Status == "cancelled" {
		if req.ExpectedVersion != nil && task.Version != *req.ExpectedVersion {
			return model.ManagedTask{}, &ActionExecError{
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
		return task, nil
	}

	// External workflow path (tasks.md §3, V2-13).
	if task.Kind == model.TaskKindExternalWorkflow && task.ExternalRef != nil {
		// Step 1: Durably mark Cancelling=true BEFORE calling remote endpoint (tasks.md §3).
		markingTask, _, mErr := e.store.UpdateTaskAndAttemptAtomic(task.ID, "", req.ExpectedVersion, caller.SourceLabel(), func(t *model.ManagedTask, _ *model.TaskAttempt) error {
			if t.Status == "completed" {
				return storage.ErrTaskTerminal
			}
			t.Cancelling = true
			t.Status = "cancelling"
			t.WaitingReason = "cancellation requested: " + reason
			return nil
		})
		if mErr != nil {
			if errors.Is(mErr, storage.ErrTaskTerminal) {
				latest, _, _ := e.loadTaskAuthoritative(task.ID)
				return model.ManagedTask{}, &ActionExecError{
					Status:  http.StatusConflict,
					Code:    "task_already_completed",
					Message: fmt.Sprintf("task %q completed before cancellation could be applied", task.ID),
					Details: latest,
				}
			}
			return model.ManagedTask{}, translateStorageError(mErr)
		}
		e.syncTaskCache(markingTask)
		e.broadcastTaskChanged(markingTask)

		extClient := e.getExternalTaskClient()
		now := e.now().UTC()
		if extClient == nil {
			// No external transport attached: mark cancelled directly on local record.
			finalTask, _, fErr := e.store.UpdateTaskAndAttemptAtomic(task.ID, "", nil, caller.SourceLabel(), func(t *model.ManagedTask, _ *model.TaskAttempt) error {
				if t.Status == "completed" {
					return nil
				}
				t.Cancelling = false
				t.Status = "cancelled"
				t.FailureReason = reason
				t.WaitingReason = ""
				if t.ExternalRef != nil {
					t.ExternalRef.RemoteStatus = "cancelled"
					t.ExternalRef.LastCheckedAt = now
				}
				return nil
			})
			if fErr != nil {
				return model.ManagedTask{}, translateStorageError(fErr)
			}
			e.syncTaskCache(finalTask)
			e.broadcastTaskChanged(finalTask)
			if finalTask.Status == "cancelled" {
				e.cancelWaitTicketsForOwner(finalTask.ID, finalTask.SegmentID, reason)
			}
			return finalTask, nil
		}

		// Step 2: Dispatch cancel strictly to this task's exact ExternalTaskRef (e.g. B/42, never A/42).
		cRes, cErr := extClient.CancelExternalTask(ctx, *markingTask.ExternalRef)

		// Step 3: Reconcile verified remote outcome atomically, ensuring a racing completion that
		// arrived while cancel was in flight is NEVER overwritten back to cancelled!
		finalTask, _, fErr := e.store.UpdateTaskAndAttemptAtomic(task.ID, "", nil, caller.SourceLabel(), func(t *model.ManagedTask, _ *model.TaskAttempt) error {
			if t.Status == "completed" {
				// Completion raced ahead and already settled; keep verified completed fact!
				t.Cancelling = false
				t.WaitingReason = ""
				return nil
			}
			if t.ExternalRef != nil {
				t.ExternalRef.LastCheckedAt = now
			}
			if cErr != nil || cRes.Offline || cRes.Uncertain {
				// Remote offline or uncertain -> preserve last confirmed fact, stay needs_verification!
				t.NeedsVerification = true
				if cErr != nil {
					t.VerificationReason = "remote_cancel_uncertain: " + sanitizeTaskError(cErr.Error())
				} else if cRes.Offline {
					t.VerificationReason = "remote_connection_offline"
				} else {
					t.VerificationReason = "remote_cancel_uncertain"
				}
				t.Status = "needs_verification"
				t.WaitingReason = t.VerificationReason
				if t.ExternalRef != nil {
					t.ExternalRef.Offline = cRes.Offline || cErr != nil
					if cRes.Evidence != "" {
						t.ExternalRef.LastVerifiedEvidence = cRes.Evidence
					}
				}
				return nil
			}
			if cRes.AlreadyCompleted {
				// Verified remote fact: completed before cancel took effect!
				t.Cancelling = false
				t.NeedsVerification = false
				t.VerificationReason = ""
				t.WaitingReason = ""
				t.Status = "completed"
				t.Evidence = firstNonEmptyString(cRes.Evidence, t.Evidence)
				if !t.CompletionNotified {
					t.CompletionNotified = true
				}
				if t.ExternalRef != nil {
					t.ExternalRef.Offline = false
					t.ExternalRef.RemoteStatus = "completed"
					if cRes.RemoteSeq > t.ExternalRef.LastRemoteSeq {
						t.ExternalRef.LastRemoteSeq = cRes.RemoteSeq
					}
					t.ExternalRef.LastVerifiedEvidence = firstNonEmptyString(cRes.Evidence, "completed_before_cancel")
				}
				return nil
			}
			// Confirmed cancelled.
			t.Cancelling = false
			t.NeedsVerification = false
			t.VerificationReason = ""
			t.WaitingReason = ""
			t.Status = "cancelled"
			t.FailureReason = reason
			t.Evidence = firstNonEmptyString(cRes.Evidence, t.Evidence)
			if t.ExternalRef != nil {
				t.ExternalRef.Offline = false
				t.ExternalRef.RemoteStatus = firstNonEmptyString(cRes.RemoteStatus, "cancelled")
				if cRes.RemoteSeq > t.ExternalRef.LastRemoteSeq {
					t.ExternalRef.LastRemoteSeq = cRes.RemoteSeq
				}
				t.ExternalRef.LastVerifiedEvidence = firstNonEmptyString(cRes.Evidence, "cancelled")
			}
			return nil
		})
		if fErr != nil {
			return model.ManagedTask{}, translateStorageError(fErr)
		}
		e.syncTaskCache(finalTask)
		e.broadcastTaskChanged(finalTask)
		if finalTask.Status == "cancelled" {
			e.cancelWaitTicketsForOwner(finalTask.ID, finalTask.SegmentID, reason)
		}
		return finalTask, nil
	}

	// Internal fork task cancellation path (V2-52): check optimistic version BEFORE sealing
	// so a stale version conflict never seals an active segment, then revoke credentials,
	// seal active segment, bump ActiveEpoch, mark active attempt cancelled, and stop retries.
	if req.ExpectedVersion != nil && task.Version != *req.ExpectedVersion {
		return model.ManagedTask{}, &ActionExecError{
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
	handoffRef := ""
	if task.SegmentID != "" {
		handoffRef = e.sealSegmentCheckpointQuietly(task.SegmentID, "task_cancelled: "+reason)
	}
	now := e.now().UTC()
	updatedTask, _, uErr := e.store.UpdateTaskAndAttemptAtomic(task.ID, task.ActiveAttemptID, req.ExpectedVersion, caller.SourceLabel(), func(t *model.ManagedTask, a *model.TaskAttempt) error {
		if t.Status == "completed" {
			return storage.ErrTaskTerminal
		}
		t.Cancelling = false
		t.Status = "cancelled"
		t.FailureReason = reason
		t.WaitingReason = ""
		t.ActiveEpoch++
		if handoffRef != "" {
			t.HandoffRef = handoffRef
		}
		if a != nil && !a.Status.IsTerminal() {
			a.Status = model.AttemptStatusCancelled
			a.LastErrorClass = model.FailureOwnerCancelled
			a.LastError = reason
			a.HandoffRef = handoffRef
			a.HandoffSource = "core-checkpoint"
			a.FinishedAt = now
		}
		return nil
	})
	if uErr != nil {
		if errors.Is(uErr, storage.ErrTaskTerminal) {
			latest, _, _ := e.loadTaskAuthoritative(task.ID)
			return model.ManagedTask{}, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "task_already_completed",
				Message: fmt.Sprintf("task %q already completed", task.ID),
				Details: latest,
			}
		}
		return model.ManagedTask{}, translateStorageError(uErr)
	}
	e.revokeTaskSegmentCredentials(updatedTask.ID)
	e.cancelWaitTicketsForOwner(updatedTask.ID, updatedTask.SegmentID, reason)
	e.syncTaskCache(updatedTask)
	e.broadcastTaskChanged(updatedTask)
	return updatedTask, nil
}

// ReceiveExternalTaskEvent ingests an external workflow status update keyed strictly by
// (connection, remote_id) so A/42 and B/42 never collide, out-of-order/stale events never
// overwrite newer or terminal state, and duplicate completions notify strictly once (V2-13).
func (e *Engine) ReceiveExternalTaskEvent(
	connection string,
	remoteID string,
	ev ExternalTaskEvent,
) (AttemptCallbackResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return AttemptCallbackResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	in := externalTaskInput{connection: connection, remoteID: remoteID, event: ev}
	err := e.lifeLoop(context.Background(), &in)
	return in.result, mapContextOrActionError(err)
}

func (e *Engine) onExternalTask(connection, remoteID string, ev ExternalTaskEvent) (AttemptCallbackResult, *ActionExecError) {
	task, found, err := e.store.FindTaskByExternalRef(connection, remoteID)
	if err != nil {
		return AttemptCallbackResult{}, translateStorageError(err)
	}
	if !found {
		return AttemptCallbackResult{}, &ActionExecError{
			Status:  http.StatusNotFound,
			Code:    "external_task_not_found",
			Message: fmt.Sprintf("no external task bound to %s/%s", connection, remoteID),
		}
	}

	rejectStale := func(reason string) (AttemptCallbackResult, *ActionExecError) {
		saved, sErr := e.store.RecordStaleReceiptAtomic(task.ID, model.StaleReceiptRecord{
			ReceiptID:      strings.TrimSpace(ev.EventID),
			TaskID:         task.ID,
			RemoteSeq:      ev.RemoteSeq,
			Kind:           "external_event:" + strings.TrimSpace(ev.Status),
			Status:         ev.Status,
			Summary:        firstNonEmptyString(ev.Summary, ev.Evidence),
			RejectedReason: reason,
			ReceivedAt:     e.now().UTC(),
		})
		if sErr != nil {
			return AttemptCallbackResult{}, translateStorageError(sErr)
		}
		e.syncTaskCache(saved)
		return AttemptCallbackResult{
			Accepted:       false,
			Stale:          true,
			RejectedReason: reason,
			Notified:       false,
			Task:           saved,
		}, nil
	}

	// Reject stale sequence numbers or any post-terminal state overwrite (V2-13).
	if task.Status == "completed" || task.Status == "cancelled" {
		return rejectStale(fmt.Sprintf("task_already_%s", task.Status))
	}
	if task.ExternalRef != nil && ev.RemoteSeq > 0 && ev.RemoteSeq <= task.ExternalRef.LastRemoteSeq {
		return rejectStale(fmt.Sprintf("out_of_order_remote_seq: got %d <= last %d", ev.RemoteSeq, task.ExternalRef.LastRemoteSeq))
	}

	now := e.now().UTC()
	notified := false
	updated, _, uErr := e.store.UpdateTaskAndAttemptAtomic(task.ID, "", nil, "external:"+connection+"/"+remoteID, func(t *model.ManagedTask, _ *model.TaskAttempt) error {
		if t.Status == "completed" || t.Status == "cancelled" {
			return storage.ErrTaskTerminal
		}
		if t.ExternalRef != nil && ev.RemoteSeq > 0 && ev.RemoteSeq <= t.ExternalRef.LastRemoteSeq {
			return storage.ErrStaleAttemptEpoch
		}
		if t.ExternalRef != nil {
			t.ExternalRef.Offline = false
			t.ExternalRef.LastCheckedAt = now
			if ev.RemoteSeq > t.ExternalRef.LastRemoteSeq {
				t.ExternalRef.LastRemoteSeq = ev.RemoteSeq
			}
			if ev.Status != "" {
				t.ExternalRef.RemoteStatus = ev.Status
			}
			if ev.Evidence != "" {
				t.ExternalRef.LastVerifiedEvidence = ev.Evidence
			}
		}
		if strings.TrimSpace(ev.Summary) != "" {
			t.ProgressNote = strings.TrimSpace(ev.Summary)
		}
		if strings.TrimSpace(ev.Evidence) != "" {
			t.Evidence = strings.TrimSpace(ev.Evidence)
		}
		if ref := strings.TrimSpace(ev.ResultRef); ref != "" && !slices.Contains(t.ReusedArtifacts, ref) {
			t.ReusedArtifacts = append(t.ReusedArtifacts, ref)
		}
		switch strings.TrimSpace(ev.Status) {
		case "completed":
			// Verified completion wins even if a cancel was racing in flight!
			t.Cancelling = false
			t.NeedsVerification = false
			t.VerificationReason = ""
			t.WaitingReason = ""
			t.Status = "completed"
			if !t.CompletionNotified {
				t.CompletionNotified = true
				notified = true
			}
		case "cancelled":
			t.Cancelling = false
			t.NeedsVerification = false
			t.VerificationReason = ""
			t.WaitingReason = ""
			t.Status = "cancelled"
		case "failed":
			t.Cancelling = false
			t.Status = "blocked"
			t.FailureReason = firstNonEmptyString(ev.Evidence, ev.Summary, "remote_failed")
		}
		return nil
	})
	if uErr != nil {
		if errors.Is(uErr, storage.ErrTaskTerminal) || errors.Is(uErr, storage.ErrStaleAttemptEpoch) {
			return rejectStale(uErr.Error())
		}
		return AttemptCallbackResult{}, translateStorageError(uErr)
	}
	e.syncTaskCache(updated)
	e.broadcastTaskChanged(updated)
	return AttemptCallbackResult{
		Accepted: true,
		Stale:    false,
		Notified: notified,
		Task:     updated,
	}, nil
}

// RefreshExternalTask queries the bound remote connection for an external task's latest confirmed
// status without re-executing writes or conflating connections when offline (V2-13).
func (e *Engine) RefreshExternalTask(
	ctx context.Context,
	caller model.CallerIdentity,
	taskID string,
) (model.ManagedTask, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ManagedTask{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	task, found, err := e.loadTaskAuthoritative(taskID)
	if err != nil {
		return model.ManagedTask{}, translateStorageError(err)
	}
	if !found {
		return model.ManagedTask{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "task not found"}
	}
	if task.Kind != model.TaskKindExternalWorkflow || task.ExternalRef == nil {
		return task, nil
	}
	extClient := e.getExternalTaskClient()
	if extClient == nil {
		return task, nil
	}
	st, qErr := extClient.QueryExternalTask(ctx, *task.ExternalRef)
	now := e.now().UTC()
	updated, _, uErr := e.store.UpdateTaskAndAttemptAtomic(task.ID, "", nil, caller.SourceLabel(), func(t *model.ManagedTask, _ *model.TaskAttempt) error {
		if t.ExternalRef == nil {
			return nil
		}
		t.ExternalRef.LastCheckedAt = now
		if qErr != nil || st.Offline {
			// Offline: preserve last confirmed state & LastCheckedAt without overwriting status!
			t.ExternalRef.Offline = true
			return nil
		}
		t.ExternalRef.Offline = false
		if st.RemoteSeq > 0 && st.RemoteSeq < t.ExternalRef.LastRemoteSeq {
			return nil
		}
		if st.RemoteSeq > t.ExternalRef.LastRemoteSeq {
			t.ExternalRef.LastRemoteSeq = st.RemoteSeq
		}
		if st.RemoteStatus != "" {
			t.ExternalRef.RemoteStatus = st.RemoteStatus
		}
		if st.Evidence != "" {
			t.ExternalRef.LastVerifiedEvidence = st.Evidence
			t.Evidence = st.Evidence
		}
		if st.ResultRef != "" && !slices.Contains(t.ReusedArtifacts, st.ResultRef) {
			t.ReusedArtifacts = append(t.ReusedArtifacts, st.ResultRef)
		}
		if t.Status != "completed" && t.Status != "cancelled" {
			switch st.RemoteStatus {
			case "completed":
				t.Status = "completed"
				t.Cancelling = false
				t.NeedsVerification = false
				t.VerificationReason = ""
				if !t.CompletionNotified {
					t.CompletionNotified = true
				}
			case "cancelled":
				t.Status = "cancelled"
				t.Cancelling = false
				t.NeedsVerification = false
				t.VerificationReason = ""
			}
		}
		return nil
	})
	if uErr != nil {
		return model.ManagedTask{}, translateStorageError(uErr)
	}
	e.syncTaskCache(updated)
	e.broadcastTaskChanged(updated)
	return updated, nil
}

// GetTaskAttempts returns the authoritative task along with all ordered TaskAttempts,
// pending external operations, and read-only stale receipts (V2-13, V2-52, V2-53).
func (e *Engine) GetTaskAttempts(taskID string) (model.TaskAttemptsResponse, *ActionExecError) {
	task, found, err := e.loadTaskAuthoritative(taskID)
	if err != nil {
		return model.TaskAttemptsResponse{}, translateStorageError(err)
	}
	if !found {
		return model.TaskAttemptsResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "task not found"}
	}
	attempts, err := e.store.ListTaskAttempts(task.ID)
	if err != nil {
		return model.TaskAttemptsResponse{}, translateStorageError(err)
	}
	task.AvailableActions = model.ComputeTaskAvailableActions(task)
	return model.TaskAttemptsResponse{
		Task:          task,
		Attempts:      attempts,
		PendingOps:    slices.Clone(task.PendingOps),
		StaleReceipts: slices.Clone(task.StaleReceipts),
	}, nil
}

func (e *Engine) broadcastTaskChanged(task model.ManagedTask) {
	_ = e.lifeLoop(context.Background(), task)
}

func (e *Engine) publishTaskChange(task model.ManagedTask) {
	tCopy := task
	e.broadcast(model.Event{
		Kind:        model.EventTaskChanged,
		Timestamp:   e.now().UTC(),
		WorkspaceID: task.Workspace,
		BranchRef:   task.BranchRef,
		SegmentID:   task.SegmentID,
		Task:        &tCopy,
	})
}
