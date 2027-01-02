package core

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
)

func TestP208_ExternalAgentJSONPolicyLoginFingerprintAndSecretProtection(t *testing.T) {
	dataDir := t.TempDir()
	agentsDir := model.AgentsDir(dataDir)
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatalf("mkdir agentsDir: %v", err)
	}

	// Use current test binary as an existing local executable so DiscoverAgentsInDir marks Installed=true.
	localBin := os.Args[0]
	profileDirB := filepath.Join(t.TempDir(), "profile-b")

	writeManifest := func(filename string, doc map[string]any) {
		t.Helper()
		raw, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			t.Fatalf("marshal %s: %v", filename, err)
		}
		if err := os.WriteFile(filepath.Join(agentsDir, filename), raw, 0o644); err != nil {
			t.Fatalf("write %s: %v", filename, err)
		}
	}

	// Two external agent.json aliases sharing the exact same binary & default login profile.
	writeManifest("ext-shared-1.json", map[string]any{
		"id":      "ext-shared-1",
		"name":    "External Shared 1",
		"command": localBin,
	})
	writeManifest("ext-shared-2.json", map[string]any{
		"id":      "ext-shared-2",
		"name":    "External Shared 2",
		"command": localBin,
	})
	// Third external agent.json using the same binary but declaring a distinct login profile dir
	// and a custom non-obvious env key that must be protected by isSecretConfigKey.
	writeManifest("ext-isolated.json", map[string]any{
		"id":              "ext-isolated",
		"name":            "External Isolated",
		"command":         localBin,
		"auto_mode_id":    "ext-auto",
		"model_option_id": "ext_model",
		"effort_opt_id":   "ext_effort",
		"env": map[string]string{
			"DOROTHY_LOGIN_PROFILE": profileDirB,
			"EXT_PRIVATE_CRED":      "do-not-expose-12345",
		},
	})
	// Malformed JSON file in the same directory must be isolated without breaking discovery.
	if err := os.WriteFile(filepath.Join(agentsDir, "broken.json"), []byte("{bad-json"), 0o644); err != nil {
		t.Fatalf("write broken.json: %v", err)
	}

	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	cfg.Harness.Kind = "ext-isolated"
	cfg.Harness.Model = "allowed-model"
	cfg.HarnessPolicies = map[string]model.HarnessPolicy{
		"ext-isolated": {
			HarnessID: "ext-isolated",
			Mode:      model.PolicyModeAllowlist,
			Models: map[string]model.ModelPermissionRule{
				"allowed-model": {
					ModelID:          "allowed-model",
					AllowUse:         boolPtr(true),
					AllowAutonomous:  boolPtr(true),
					PresentInCatalog: true,
				},
				"manual-only": {
					ModelID:          "manual-only",
					AllowUse:         boolPtr(true),
					AllowAutonomous:  boolPtr(false),
					PresentInCatalog: true,
				},
				"blocked-model": {
					ModelID:          "blocked-model",
					AllowUse:         boolPtr(false),
					PresentInCatalog: true,
				},
			},
		},
	}

	eng, err := NewEngine(EngineOptions{
		Config:  cfg,
		Browser: &fakeBrowser{},
		NewACPClient: func() acpclient.SessionRunner {
			return &p208MockRunner{}
		},
		// Leave DiscoverAgents nil so Engine uses real DiscoverAgentsInDir(cfg.AgentsDir(), custom).
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// 1. Discovery includes all 23 built-ins + 3 valid external agent.json entries (broken.json isolated).
	agents := eng.listAgents()
	if len(agents) != 23+3 {
		t.Fatalf("listAgents len = %d, want 26", len(agents))
	}
	byID := make(map[string]model.DiscoveredAgent, len(agents))
	for _, a := range agents {
		byID[a.ID] = a
	}

	shared1 := byID["ext-shared-1"]
	shared2 := byID["ext-shared-2"]
	isolated := byID["ext-isolated"]
	if !shared1.Installed || !shared2.Installed || !isolated.Installed {
		t.Fatalf("expected all 3 external agents installed: s1=%v s2=%v iso=%v", shared1.Installed, shared2.Installed, isolated.Installed)
	}

	// 2. RecomputeLoginIsolation detects shared login between ext-shared-1 & ext-shared-2,
	// while ext-isolated gets a distinct fingerprint from its agent.json env DOROTHY_LOGIN_PROFILE.
	if shared1.LoginEnvFingerprint == "" || shared1.LoginEnvFingerprint != shared2.LoginEnvFingerprint {
		t.Fatalf("expected identical login fingerprints for shared aliases, got %q vs %q", shared1.LoginEnvFingerprint, shared2.LoginEnvFingerprint)
	}
	if shared1.LoginIsolation != model.LoginIsolationShared || shared2.LoginIsolation != model.LoginIsolationShared {
		t.Fatalf("expected LoginIsolationShared for shared external aliases, got %q / %q", shared1.LoginIsolation, shared2.LoginIsolation)
	}
	if isolated.LoginEnvFingerprint == "" || isolated.LoginEnvFingerprint == shared1.LoginEnvFingerprint {
		t.Fatalf("expected distinct login fingerprint for ext-isolated, got %q (shared=%q)", isolated.LoginEnvFingerprint, shared1.LoginEnvFingerprint)
	}

	// 3. Secret key declared in external agent.json env is blocked by ActionConfigGet / isSecretConfigKey.
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner_cli"}
	_, execErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionConfigGet,
		Params: mustMarshalParams(t, map[string]any{"key": "EXT_PRIVATE_CRED"}),
	})
	if execErr == nil || execErr.Status != http.StatusForbidden || execErr.Code != "secret_read_forbidden" {
		t.Fatalf("expected 403 secret_read_forbidden for external agent.json env key, got: %v", execErr)
	}

	// 4. P2-08 harness/model policy applies with zero bypass to external agent.json harnesses.
	if dec := eng.EvaluateModelInvocation("ext-isolated", "allowed-model", model.CallPurposeMainChat, nil, "", "", nil); !dec.Allowed {
		t.Fatalf("expected allowed-model to be permitted on ext-isolated: %+v", dec)
	}
	if dec := eng.EvaluateModelInvocation("ext-isolated", "blocked-model", model.CallPurposeMainChat, nil, "", "", nil); dec.Allowed {
		t.Fatalf("expected blocked-model to be denied on ext-isolated: %+v", dec)
	}
	if dec := eng.EvaluateModelInvocation("ext-isolated", "manual-only", model.CallPurposeAutonomousFork, nil, "", "", nil); dec.Allowed || dec.Code != "model_autonomous_forbidden" {
		t.Fatalf("expected manual-only to be denied for autonomous fork on ext-isolated: %+v", dec)
	}
	if status, _, vErr := eng.VerifyActualSessionModel("ext-isolated", "allowed-model", "blocked-model", true, model.CallPurposeMainChat, nil, "", "", nil); vErr == nil || status != model.VerifyStatusMismatch {
		t.Fatalf("expected VerifyActualSessionModel mismatch for ext-isolated, got status=%q err=%v", status, vErr)
	}
}
