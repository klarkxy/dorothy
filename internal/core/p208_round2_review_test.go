package core

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
)

func newP208Round2Engine(t *testing.T, factory func() acpclient.SessionRunner) *Engine {
	t.Helper()
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "default-model"
	eng, err := NewEngine(EngineOptions{
		Config:       cfg,
		NewACPClient: factory,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("eng.Start: %v", err)
	}
	t.Cleanup(func() {
		_ = eng.Close()
	})
	return eng
}

func TestP208_Round2_LoginIsolationRequiresAllPeersProbed(t *testing.T) {
	eng := newP208Round2Engine(t, func() acpclient.SessionRunner {
		return &p208MockRunner{meta: acpclient.ProbeResult{CurrentModel: "m1", CurrentEffort: "medium"}}
	})

	agents := []model.DiscoveredAgent{
		{
			ID:                  "agy-probed",
			Command:             "agy",
			BinaryPath:          "/usr/local/bin/agy",
			Installed:           true,
			Probed:              true,
			LoginEnvFingerprint: "fp-probed-1",
		},
		{
			ID:         "agy-unprobed",
			Command:    "agy",
			BinaryPath: "/usr/local/bin/agy",
			Installed:  true,
			Probed:     false,
		},
	}

	out := eng.RecomputeLoginIsolation(agents)
	if out[0].LoginIsolation != model.LoginIsolationUnverified || out[0].ClaimsSeparateAccount {
		t.Fatalf("probed peer alongside unprobed same-binary peer must stay unverified, got %+v", out[0])
	}

	// Once both peers are probed with distinct fingerprints, isolated claim is valid.
	agents[1].Probed = true
	agents[1].LoginEnvFingerprint = "fp-probed-2"
	out2 := eng.RecomputeLoginIsolation(agents)
	if out2[0].LoginIsolation != model.LoginIsolationIsolated || !out2[0].ClaimsSeparateAccount {
		t.Fatalf("expected isolated when all same-binary peers are probed with distinct fingerprints, got %+v", out2[0])
	}
}

func TestP208_Round2_DreamRevocationCancelsInFlight(t *testing.T) {
	inPrompt := make(chan struct{})
	var promptCancelled atomic.Bool

	eng := newP208Round2Engine(t, func() acpclient.SessionRunner {
		return &p208MockRunner{
			meta: acpclient.ProbeResult{CurrentModel: "dream-model", CurrentEffort: "medium"},
			onPrompt: func(ctx context.Context, _ string, _ string, _ func(model.TurnEvent)) (string, error) {
				close(inPrompt)
				<-ctx.Done()
				promptCancelled.Store(true)
				return "", ctx.Err()
			},
		}
	})

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient}
	cfg := eng.getConfig()
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "dream-model"
	if err := eng.applyConfigUpdate(cfg, "test_setup"); err != nil {
		t.Fatalf("applyConfigUpdate: %v", err)
	}
	if _, execErr := eng.UpdateHarnessPolicy(owner, "claude", model.HarnessPolicySetRequest{
		Models: map[string]model.ModelPolicyPatch{
			"dream-model": {AllowUse: boolPtr(true), AllowAutonomous: boolPtr(true)},
		},
	}); execErr != nil {
		t.Fatalf("enable dream-model: %v", execErr)
	}
	if _, err := eng.history.Append(model.SpeakerMaster, "remember this for dream", "main", ""); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	dreamDone := make(chan error, 1)
	go func() {
		_, err := eng.TriggerDream(context.Background(), true)
		dreamDone <- err
	}()

	select {
	case <-inPrompt:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for TriggerDream to enter Prompt")
	}

	// Revoke ONLY AllowAutonomous while keeping AllowUse=true on main.
	if _, execErr := eng.UpdateHarnessPolicy(owner, "claude", model.HarnessPolicySetRequest{
		Models: map[string]model.ModelPolicyPatch{
			"dream-model": {AllowUse: boolPtr(true), AllowAutonomous: boolPtr(false)},
		},
	}); execErr != nil {
		t.Fatalf("revoke AllowAutonomous: %v", execErr)
	}

	select {
	case err := <-dreamDone:
		if err != nil {
			t.Logf("dream ended: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for TriggerDream to stop after AllowAutonomous revocation")
	}
	if !promptCancelled.Load() {
		t.Fatal("expected in-flight dream Prompt context to be cancelled on AllowAutonomous revocation")
	}
}

func TestP208_Round2_OneShotGrantConsumptionAndReleaseGate(t *testing.T) {
	// 1. Empty TaskID must NEVER wildcard-match a non-empty taskID.
	grant := &model.SegmentModelGrant{
		SegmentID: "seg-1",
		TaskID:    "",
		Harness:   model.HarnessClaude,
		Model:     "manual-only",
		OneShot:   true,
	}
	if grant.Matches("seg-1", "task-123", model.HarnessClaude, "manual-only") {
		t.Fatal("empty grant.TaskID must not wildcard-match non-empty taskID")
	}
	if !grant.Matches("seg-1", "", model.HarnessClaude, "manual-only") {
		t.Fatal("exact empty TaskID match should succeed")
	}

	eng := newP208Round2Engine(t, func() acpclient.SessionRunner {
		return &p208MockRunner{meta: acpclient.ProbeResult{CurrentModel: "manual-only", CurrentEffort: "medium"}}
	})
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient}

	if _, execErr := eng.UpdateHarnessPolicy(owner, "claude", model.HarnessPolicySetRequest{
		Models: map[string]model.ModelPolicyPatch{
			"manual-only": {AllowUse: boolPtr(true), AllowAutonomous: boolPtr(false)},
		},
	}); execErr != nil {
		t.Fatalf("configure manual-only model: %v", execErr)
	}

	// 2. Master passing Harness/Model WITHOUT ExplicitMasterGrant MUST be denied for task fork on manual-only model.
	if _, _, fErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: "main",
		BranchRef:       "branch/no-explicit-grant",
		Role:            model.SegmentRoleTask,
		Harness:         model.HarnessClaude,
		Model:           "manual-only",
	}); fErr == nil || fErr.Status != http.StatusForbidden {
		t.Fatalf("expected 403 when ExplicitMasterGrant is false on manual-only model, got %v", fErr)
	}

	// 3. With ExplicitMasterGrant=true, Turn 1 succeeds and consumes the one-shot grant; Turn 2 MUST be denied!
	forkResp, _, fErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID:     "main",
		BranchRef:           "branch/oneshot-consume",
		Role:                model.SegmentRoleTask,
		Harness:             model.HarnessClaude,
		Model:               "manual-only",
		ExplicitMasterGrant: true,
	})
	if fErr != nil {
		t.Fatalf("ForkSegmentWithGrant with ExplicitMasterGrant: %v", fErr)
	}
	segID := forkResp.Segment.SegmentID
	if _, err := eng.ExecuteSegmentTurn(context.Background(), segID, "turn 1"); err != nil {
		t.Fatalf("Turn 1 with one-shot grant failed: %v", err)
	}
	if _, err := eng.ExecuteSegmentTurn(context.Background(), segID, "turn 2"); !errors.Is(err, ErrModelAutonomousForbidden) {
		t.Fatalf("Turn 2 after one-shot consumption = %v, want ErrModelAutonomousForbidden", err)
	}

	// 4. ReleaseSegment back to dot on a manual-only model MUST be rejected by CallPurposeAutonomousTakeover!
	takeResp, tErr := eng.TakeoverSegment(owner, model.SegmentControlRequest{
		SegmentID:       segID,
		ExpectedVersion: int64Ptr(forkResp.Branch.ControlVersion),
	})
	if tErr != nil {
		t.Fatalf("TakeoverSegment: %v", tErr)
	}
	if _, rErr := eng.ReleaseSegment(owner, model.SegmentControlRequest{
		SegmentID:       segID,
		ExpectedVersion: int64Ptr(takeResp.Branch.ControlVersion),
		Controller:      "dot",
	}); rErr == nil || rErr.Status != http.StatusForbidden || rErr.Code != "model_autonomous_forbidden" {
		t.Fatalf("ReleaseSegment to dot on manual-only model = %v, want 403 model_autonomous_forbidden", rErr)
	}
}

func TestP208_Round2_SegmentReuseEffortSyncAndRedactedDiff(t *testing.T) {
	var runnerMu sync.Mutex
	var lastRunner *p208MockRunner
	eng := newP208Round2Engine(t, func() acpclient.SessionRunner {
		r := &p208MockRunner{meta: acpclient.ProbeResult{CurrentModel: "effort-model", CurrentEffort: "low"}}
		runnerMu.Lock()
		lastRunner = r
		runnerMu.Unlock()
		return r
	})
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient}
	cfg := eng.getConfig()
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "effort-model"
	cfg.Harness.Effort = "low"
	cfg.CustomAgents = []model.CustomAgentConfig{{
		ID:      "custom-secret",
		Command: "echo",
		Env:     map[string]string{"API_KEY": "super-secret-value"},
	}}
	if err := eng.applyConfigUpdate(cfg, "setup"); err != nil {
		t.Fatalf("setup applyConfigUpdate: %v", err)
	}

	// Redacted secret round-trip in applyConfigUpdate must not falsely mark custom_agents as changed.
	redacted := eng.getConfig()
	redacted.CustomAgents[0].Env["API_KEY"] = "[REDACTED]"
	redacted.FontSize = 16
	verBefore := eng.ConfigVersion()
	if err := eng.applyConfigUpdate(redacted, "font_only"); err != nil {
		t.Fatalf("applyConfigUpdate with redacted secret: %v", err)
	}
	if eng.ConfigVersion() != verBefore+1 {
		t.Fatalf("ConfigVersion = %d, want %d", eng.ConfigVersion(), verBefore+1)
	}
	revs := eng.ConfigHistory()
	if len(revs) == 0 {
		t.Fatal("expected non-empty ConfigHistory")
	}
	latestRev := revs[len(revs)-1]
	for _, f := range latestRev.ChangedFields {
		if f == "custom_agents" {
			t.Fatalf("untouched redacted custom_agents falsely appeared in changed_fields: %v", latestRev.ChangedFields)
		}
	}

	// Reused active segment slot applies updated global Harness.Effort via EffortSetter.
	forkResp, _, fErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: "main",
		BranchRef:       "branch/effort-reuse",
		Role:            model.SegmentRoleBranch,
		Harness:         model.HarnessClaude,
		Model:           "effort-model",
	})
	if fErr != nil {
		t.Fatalf("ForkSegmentWithGrant: %v", fErr)
	}
	if _, err := eng.ExecuteSegmentTurn(context.Background(), forkResp.Segment.SegmentID, "turn 1"); err != nil {
		t.Fatalf("turn 1: %v", err)
	}

	// Update global effort to "high" and run turn 2 on the reused slot.
	upd := eng.getConfig()
	upd.Harness.Effort = "high"
	if err := eng.applyConfigUpdate(upd, "effort_high"); err != nil {
		t.Fatalf("update effort: %v", err)
	}
	if _, err := eng.ExecuteSegmentTurn(context.Background(), forkResp.Segment.SegmentID, "turn 2"); err != nil {
		t.Fatalf("turn 2: %v", err)
	}

	runnerMu.Lock()
	r := lastRunner
	runnerMu.Unlock()
	if r == nil || r.SessionMetadata().CurrentEffort != "high" {
		t.Fatalf("expected reused segment slot to apply effort=high, got %+v", r)
	}
}
