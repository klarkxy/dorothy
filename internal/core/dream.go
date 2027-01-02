package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/persona"
	"dorothy/internal/storage"
)

const (
	dreamHistoryBatchSize    = 100
	dreamForceFallbackRecent = 30
	defaultDreamTimeout      = 2 * time.Minute
)

// TriggerDream executes an isolated background cognition reflection pass (D37).
// When force is false, normal interval/idle/cooldown gates apply.
func (e *Engine) TriggerDream(ctx context.Context, force bool) (model.DreamTriggerResponse, error) {
	in := dreamInput{force: force}
	err := e.lifeLoop(ctx, &in)
	return in.result, err
}

func (e *Engine) runDream(ctx context.Context, force bool) (model.DreamTriggerResponse, error) {
	if e.standalone {
		return model.DreamTriggerResponse{}, ErrStandaloneInference
	}
	if err := e.ensureRunning(); err != nil {
		return model.DreamTriggerResponse{}, err
	}

	e.dreamMu.Lock()
	defer e.dreamMu.Unlock()

	dreamState, err := e.store.GetDreamState()
	if err != nil {
		return model.DreamTriggerResponse{}, fmt.Errorf("core: load dream state: %w", err)
	}

	cfg := e.getConfig()
	now := e.now()

	if !force {
		seg, segErr := e.store.GetSegmentState()
		if segErr != nil {
			return model.DreamTriggerResponse{}, fmt.Errorf("core: load segment state for dream: %w", segErr)
		}
		if ok, reason := isPeriodicDreamEligible(cfg.Dream, dreamState, seg, now); !ok {
			return model.DreamTriggerResponse{
				Triggered:     false,
				SkippedReason: reason,
				State:         dreamState,
			}, nil
		}
	}

	msgs, err := e.history.Since(dreamState.LastDreamHistoryMsgID, dreamHistoryBatchSize)
	if err != nil {
		return model.DreamTriggerResponse{}, fmt.Errorf("core: read history for dream: %w", err)
	}
	if len(msgs) == 0 && force {
		msgs, err = e.history.Recent(dreamForceFallbackRecent)
		if err != nil {
			return model.DreamTriggerResponse{}, fmt.Errorf("core: read recent history for forced dream: %w", err)
		}
	}
	if len(msgs) == 0 {
		return model.DreamTriggerResponse{
			Triggered:     false,
			SkippedReason: "no_history",
			State:         dreamState,
		}, nil
	}

	withdrawn := e.withdrawnRefIDs()
	if len(withdrawn) > 0 {
		filtered := make([]model.HistoryMessage, 0, len(msgs))
		for _, m := range msgs {
			if _, isWithdrawn := withdrawn[m.ID]; isWithdrawn {
				continue
			}
			filtered = append(filtered, m)
		}
		msgs = filtered
	}
	if len(msgs) == 0 {
		return model.DreamTriggerResponse{
			Triggered:     false,
			SkippedReason: "no_history",
			State:         dreamState,
		}, nil
	}

	// P2-08 (V2-58): Dream is autonomous and requires allow_use && allow_autonomous.
	// When denied or unavailable, skip without starting any model or advancing dream cursor.
	preDec := e.EvaluateModelInvocation(string(cfg.Harness.Kind), cfg.Harness.Model, model.CallPurposeDream, nil, "", "", nil)
	if !preDec.Allowed {
		return model.DreamTriggerResponse{
			Triggered:     false,
			SkippedReason: "model_policy_denied: " + preDec.Reason,
			State:         dreamState,
		}, nil
	}

	// P3-02 (D146, V3-02): Coordinate dream passes through the unified concurrency manager
	// so dream defers cleanly under foreground/background load without advancing its cursor.
	dreamLease, dreamLeaseErr := e.Concurrency().TryAcquireDreamSlot(ctx, cfg.Harness.Kind, "dream")
	if dreamLeaseErr != nil {
		if errors.Is(dreamLeaseErr, ErrDreamDeferred) {
			return model.DreamTriggerResponse{
				Triggered:     false,
				SkippedReason: "dream_deferred_under_load",
				State:         dreamState,
			}, nil
		}
		return model.DreamTriggerResponse{}, dreamLeaseErr
	}
	dreamReleaseReason := ReleaseReasonError
	defer func() {
		dreamLease.Release(dreamReleaseReason)
	}()

	dreamEpoch := e.driverEpoch.Load()
	baseVersion := dreamState.CognitionStoreVersion
	lastMsgID := msgs[len(msgs)-1].ID

	agreements, err := e.store.ListAgreements(false)
	if err != nil {
		return model.DreamTriggerResponse{}, fmt.Errorf("core: list agreements for dream: %w", err)
	}
	cognitions, err := e.store.ListCognitions(false)
	if err != nil {
		return model.DreamTriggerResponse{}, fmt.Errorf("core: list cognitions for dream: %w", err)
	}

	prompt := persona.BuildDreamPrompt(persona.DreamInput{
		LastDreamAt:     dreamState.LastDreamAt,
		Agreements:      agreements,
		Cognitions:      cognitions,
		HistoryMessages: msgs,
	})

	dreamDir := filepath.Join(cfg.DataDir, "dream-workspace")
	if err := os.MkdirAll(dreamDir, 0o755); err != nil {
		return model.DreamTriggerResponse{}, fmt.Errorf("core: create dream workspace: %w", err)
	}

	dreamCtx := ctx
	if dreamCtx == nil {
		dreamCtx = context.Background()
	}
	var timeoutCancel context.CancelFunc
	if _, hasDeadline := dreamCtx.Deadline(); !hasDeadline {
		dreamCtx, timeoutCancel = context.WithTimeout(dreamCtx, defaultDreamTimeout)
		defer timeoutCancel()
	}
	dreamCtx, dreamCancel := context.WithCancel(dreamCtx)
	e.setDreamCancel(dreamCancel)
	defer func() {
		e.setDreamCancel(nil)
		dreamCancel()
	}()

	// Start an isolated short-lived ACP runner WITHOUT DOROTHY_ADDR/DOROTHY_TOKEN/DOROTHY_HOME/DorothyBinDir
	// so the dream pass physically cannot invoke doro write tools (D37).
	runner := e.newACPClient()
	defer func() {
		_ = runner.Close()
	}()

	recordFailure := func(runErr error) (model.DreamTriggerResponse, error) {
		if e.driverEpoch.Load() != dreamEpoch {
			return model.DreamTriggerResponse{
				Triggered:     true,
				SkippedReason: "stale_driver_epoch",
				State:         dreamState,
			}, nil
		}
		if latest, lErr := e.store.GetDreamState(); lErr == nil {
			latest.LastFailureAt = now.UTC()
			_ = e.store.SaveDreamState(latest)
		}
		return model.DreamTriggerResponse{}, runErr
	}

	if err := runner.Start(dreamCtx, acpclient.StartOptions{
		CWD:               dreamDir,
		Config:            cfg.Harness,
		CustomAgents:      cfg.CustomAgents,
		AgentsDir:         cfg.AgentsDir(),
		DorothyRestricted: true,
	}); err != nil {
		return recordFailure(fmt.Errorf("core: start dream acp runner: %w", err))
	}
	e.Concurrency().SetActiveDreamRunner(runner, cfg.Harness.Kind)
	defer e.Concurrency().SetActiveDreamRunner(nil, "")

	sessionID, err := runner.NewSession(dreamCtx, dreamDir, cfg.Harness.Model, cfg.Harness.Effort)
	if err != nil {
		return recordFailure(fmt.Errorf("core: create dream session: %w", err))
	}

	// P2-08 (V2-58, V2-59): Verify actual effective model BEFORE sending first dream Prompt.
	var actualModel string
	var hasMeta bool
	if mp, ok := runner.(acpclient.SessionMetadataProvider); ok {
		hasMeta = true
		actualModel = mp.SessionMetadata().CurrentModel
	}
	if _, reason, vErr := e.VerifyActualSessionModel(
		string(cfg.Harness.Kind),
		cfg.Harness.Model,
		actualModel,
		hasMeta,
		model.CallPurposeDream,
		nil,
		"",
		"",
		nil,
	); vErr != nil {
		return model.DreamTriggerResponse{
			Triggered:     false,
			SkippedReason: "model_verification_failed: " + reason,
			State:         dreamState,
		}, nil
	}

	effectiveDreamModel := firstNonEmptyString(actualModel, cfg.Harness.Model)
	if prePromptDec := e.EvaluateModelInvocation(string(cfg.Harness.Kind), effectiveDreamModel, model.CallPurposeDream, nil, "", "", nil); !prePromptDec.Allowed {
		return model.DreamTriggerResponse{
			Triggered:     false,
			SkippedReason: "policy_revoked: " + prePromptDec.Reason,
			State:         dreamState,
		}, nil
	}

	var output strings.Builder
	if _, err := runner.Prompt(dreamCtx, sessionID, prompt, func(ev model.TurnEvent) {
		if ev.Type == model.TurnEventTextDelta {
			output.WriteString(ev.Text)
		}
	}); err != nil {
		if errors.Is(err, context.Canceled) || dreamCtx.Err() != nil {
			dreamReleaseReason = ReleaseReasonCancelled
		} else if !runner.Alive() {
			dreamReleaseReason = ReleaseReasonProcessExit
		}
		return recordFailure(fmt.Errorf("core: dream prompt failed: %w", err))
	}

	res, err := persona.ParseDreamResult(output.String())
	if err != nil {
		return recordFailure(fmt.Errorf("core: parse dream result: %w", err))
	}

	if e.driverEpoch.Load() != dreamEpoch {
		return model.DreamTriggerResponse{
			Triggered:     true,
			SkippedReason: "stale_driver_epoch",
			Result:        &res,
			State:         dreamState,
		}, nil
	}
	if preCommitDec := e.EvaluateModelInvocation(string(cfg.Harness.Kind), effectiveDreamModel, model.CallPurposeDream, nil, "", "", nil); !preCommitDec.Allowed {
		return model.DreamTriggerResponse{
			Triggered:     true,
			SkippedReason: "policy_revoked: " + preCommitDec.Reason,
			Result:        &res,
			State:         dreamState,
		}, nil
	}

	changed, updatedState, err := e.store.ApplyDreamOps(baseVersion, res, lastMsgID, now)
	if err != nil {
		if errors.Is(err, storage.ErrVersionConflict) {
			return model.DreamTriggerResponse{
				Triggered:     true,
				SkippedReason: "version_conflict",
				Result:        &res,
				State:         updatedState,
			}, nil
		}
		return recordFailure(fmt.Errorf("core: apply dream ops: %w", err))
	}

	if changed || strings.TrimSpace(res.AgreementNotes) != "" {
		_, _ = e.markNeedsRotation("dream_updated")
		e.emitMemoryChanged()
		e.emitStatusChanged()
	}

	dreamReleaseReason = ReleaseReasonSuccess
	return model.DreamTriggerResponse{
		Triggered: true,
		Result:    &res,
		State:     updatedState,
	}, nil
}
