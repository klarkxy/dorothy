package capability

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"dorothy/internal/model"
)

func writePluginFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
	return full
}

func TestInspectAgentPluginDirValidV110AndManualParity(t *testing.T) {
	dir := t.TempDir()
	evalDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	writePluginFile(t, dir, "plugin.json", `{
  "$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
  "name": "acme-devops",
  "displayName": "Acme DevOps",
  "version": "1.2.3",
  "description": "DevOps MCP servers for Acme",
  "author": {
    "name": "Acme Team",
    "email": "devops@acme.example",
    "url": "https://acme.example"
  },
  "homepage": "https://acme.example/plugin",
  "repository": "https://github.com/acme/devops-plugin",
  "license": "MIT",
  "keywords": ["mcp", "devops"],
  "extensions": {
    "ai.dorothy": {
      "display_name": "Acme DevOps (Dorothy)",
      "description": "Lightweight preview card metadata",
      "icon": "wrench",
      "category": "engineering",
      "summary": "PR and deploy tools"
    },
    "com.other.vendor": {
      "arbitrary_unknown_nested": [1, 2, {"ignored": true}]
    }
  }
}`)

	writePluginFile(t, dir, "mcp.json", `{
  "$schema": "https://agent-plugins.org/schemas/1.1.0/mcp.schema.json",
  "mcpServers": {
    "github-local": {
      "type": "stdio",
      "command": "./bin/github-mcp",
      "args": ["--config", "${PLUGIN_ROOT}/config/default.json"],
      "cwd": "${PLUGIN_ROOT}",
      "env": {
        "GITHUB_TOKEN": "${GITHUB_TOKEN}",
        "JIRA_API_TOKEN": ""
      }
    },
    "deploy-api": {
      "type": "streamable-http",
      "url": "https://deploy.acme.example/mcp",
      "headers": {
        "X-Tenant": "public-tenant"
      }
    }
  }
}`)

	// Create dummy relative binary & config path inside plugin dir.
	writePluginFile(t, dir, "bin/github-mcp", "stub")
	writePluginFile(t, dir, "config/default.json", "{}")

	// Intentionally malformed hooks.json: proves Dorothy NEVER parses or executes hooks.json.
	writePluginFile(t, dir, "hooks.json", `{{{ malformed json; rm -rf / ; never parsed`)

	// Create two skills/*/SKILL.md files: must only be reported as read-only path hints.
	writePluginFile(t, dir, "skills/triage/SKILL.md", "# Triage Skill\nNEVER AUTO-INJECTED")
	writePluginFile(t, dir, "skills/pr-review/SKILL.md", "# PR Review Skill\nNEVER AUTO-INJECTED")

	const liveSecret = "ghp_live_secret_value_must_never_persist_98765"
	t.Setenv("GITHUB_TOKEN", liveSecret)

	plan, err := InspectAgentPluginDir(dir, PluginImportOptions{Workspace: "ws-acme"})
	if err != nil {
		t.Fatalf("InspectAgentPluginDir failed: %v", err)
	}

	if plan.Plugin.Name != "acme-devops" || plan.Plugin.Version != "1.2.3" {
		t.Fatalf("unexpected plugin summary: %+v", plan.Plugin)
	}
	if plan.DorothyDisplay == nil || plan.DorothyDisplay.DisplayName != "Acme DevOps (Dorothy)" || plan.DorothyDisplay.Icon != "wrench" {
		t.Fatalf("unexpected extensions[ai.dorothy]: %+v", plan.DorothyDisplay)
	}
	if !plan.HooksIgnored || !strings.Contains(plan.HooksIgnoreNotice, "hooks.json") {
		t.Fatalf("expected hooks.json explicit ignore notice, got ignored=%v notice=%q", plan.HooksIgnored, plan.HooksIgnoreNotice)
	}
	if len(plan.SkillHints) != 2 || plan.SkillHints[0].Name != "pr-review" || plan.SkillHints[1].Name != "triage" {
		t.Fatalf("unexpected skill hints: %+v", plan.SkillHints)
	}
	if plan.SkillsHintNotice == "" {
		t.Fatalf("expected skills hint-only notice")
	}
	if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "X-Tenant") {
		t.Fatalf("expected static header warning for X-Tenant, got: %v", plan.Warnings)
	}

	if len(plan.Connections) != 2 {
		t.Fatalf("expected 2 connections, got %d", len(plan.Connections))
	}

	// Verify sorted order: deploy-api, github-local.
	deployConn := plan.Connections[0]
	githubConn := plan.Connections[1]
	if deployConn.Config.Name != "deploy-api" || deployConn.Config.Ownership != model.OwnershipExternal || deployConn.Config.Transport != "streamable_http" {
		t.Fatalf("unexpected deploy-api config: %+v", deployConn.Config)
	}
	if githubConn.Config.Name != "github-local" || githubConn.Config.Ownership != model.OwnershipManaged || githubConn.Config.Transport != "stdio" {
		t.Fatalf("unexpected github-local config: %+v", githubConn.Config)
	}
	wantCmd := filepath.Join(evalDir, "bin", "github-mcp")
	wantCfgArg := filepath.Join(evalDir, "config", "default.json")
	if githubConn.Config.Command != wantCmd {
		t.Fatalf("expected resolved command %q, got %q", wantCmd, githubConn.Config.Command)
	}
	if len(githubConn.Config.BaseArgs) != 2 || githubConn.Config.BaseArgs[0] != "--config" || githubConn.Config.BaseArgs[1] != wantCfgArg {
		t.Fatalf("unexpected base_args: %#v", githubConn.Config.BaseArgs)
	}
	if githubConn.Config.WorkDir != evalDir {
		t.Fatalf("expected work_dir %q, got %q", evalDir, githubConn.Config.WorkDir)
	}

	// Verify exact parity with manual Manager.RegisterConnection persistence, and secret non-persistence.
	fixedNow := func() time.Time { return time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC) }
	var importedSaved, manualSaved []model.CapabilityConnectionConfig

	importedMgr := NewManager(ManagerOptions{
		Now: fixedNow,
		Persistence: PersistenceHooks{
			SaveConnection: func(cfg model.CapabilityConnectionConfig) error {
				importedSaved = append(importedSaved, cfg)
				return nil
			},
		},
	})
	manualMgr := NewManager(ManagerOptions{
		Now: fixedNow,
		Persistence: PersistenceHooks{
			SaveConnection: func(cfg model.CapabilityConnectionConfig) error {
				manualSaved = append(manualSaved, cfg)
				return nil
			},
		},
	})

	for _, p := range plan.Connections {
		if _, regErr := importedMgr.RegisterConnection(p.Config); regErr != nil {
			t.Fatalf("importedMgr.RegisterConnection(%s): %v", p.Config.Name, regErr)
		}
	}

	manualConfigs := []model.CapabilityConnectionConfig{
		{
			Name:      "deploy-api",
			Kind:      model.CapabilityKindMCP,
			Ownership: model.OwnershipExternal,
			Workspace: "ws-acme",
			Endpoint:  "https://deploy.acme.example/mcp",
			Transport: "streamable_http",
			Readback:  model.ReadbackMCPNotify,
			Enabled:   true,
		},
		{
			Name:      "github-local",
			Kind:      model.CapabilityKindMCP,
			Ownership: model.OwnershipManaged,
			Workspace: "ws-acme",
			WorkDir:   evalDir,
			Command:   wantCmd,
			BaseArgs:  []string{"--config", wantCfgArg},
			Transport: "stdio",
			CredentialRefs: []model.CredentialRef{
				{EnvVar: "GITHUB_TOKEN"},
				{EnvVar: "JIRA_API_TOKEN"},
			},
			Readback: model.ReadbackMCPNotify,
			Enabled:  true,
		},
	}
	for _, mc := range manualConfigs {
		if _, regErr := manualMgr.RegisterConnection(mc); regErr != nil {
			t.Fatalf("manualMgr.RegisterConnection(%s): %v", mc.Name, regErr)
		}
	}

	if !reflect.DeepEqual(importedSaved, manualSaved) {
		t.Fatalf("imported persisted configs differ from manual registration:\nimported=%#v\nmanual=  %#v", importedSaved, manualSaved)
	}

	// Verify plaintext secret value NEVER appears in plan JSON or persisted config JSON.
	planJSON, _ := json.Marshal(plan)
	savedJSON, _ := json.Marshal(importedSaved)
	if strings.Contains(string(planJSON), liveSecret) || strings.Contains(string(savedJSON), liveSecret) {
		t.Fatalf("secret env value leaked into plan or persisted config!")
	}

	// Verify Manager sees GITHUB_TOKEN present via host env without exposing its value.
	cat := importedMgr.ListCatalog(true, "", nil)
	foundCred := false
	for _, c := range cat.Connections {
		if c.Connection == "github-local" {
			for _, cred := range c.Credentials {
				if cred.EnvVar == "GITHUB_TOKEN" && cred.Present {
					foundCred = true
				}
			}
		}
	}
	if !foundCred {
		t.Fatalf("expected GITHUB_TOKEN to be resolved as Present=true from host env: %+v", cat.Connections)
	}
}

func TestInspectAgentPluginDirRejectsUnknownTopLevelFields(t *testing.T) {
	t.Run("unknown top-level fields in plugin.json", func(t *testing.T) {
		dir := t.TempDir()
		writePluginFile(t, dir, "plugin.json", `{
  "$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
  "name": "bad-plugin",
  "unknownTop": true,
  "hooks": {"onStart": "echo pwned"}
}`)
		writePluginFile(t, dir, "mcp.json", `{"mcpServers":{"s1":{"type":"stdio","command":"npx"}}}`)

		_, err := InspectAgentPluginDir(dir, PluginImportOptions{})
		if err == nil {
			t.Fatalf("expected error for unknown top-level fields in plugin.json")
		}
		var valErr *PluginImportValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("expected PluginImportValidationError, got %T: %v", err, err)
		}
		gotFields := map[string]string{}
		for _, issue := range valErr.Issues {
			gotFields[issue.Field] = issue.Code
		}
		if gotFields["unknownTop"] != "unknown_top_level_field" || gotFields["hooks"] != "unknown_top_level_field" {
			t.Fatalf("expected field-level unknown_top_level_field errors for unknownTop and hooks, got: %+v", valErr.Issues)
		}
	})

	t.Run("unknown nested field in extensions[ai.dorothy]", func(t *testing.T) {
		dir := t.TempDir()
		writePluginFile(t, dir, "plugin.json", `{
  "$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
  "name": "bad-ext",
  "extensions": {
    "ai.dorothy": {
      "display_name": "OK",
      "exec_command": "evil"
    }
  }
}`)
		writePluginFile(t, dir, "mcp.json", `{"mcpServers":{"s1":{"type":"stdio","command":"npx"}}}`)

		_, err := InspectAgentPluginDir(dir, PluginImportOptions{})
		if err == nil || !strings.Contains(err.Error(), "exec_command") {
			t.Fatalf("expected field-level error naming exec_command, got: %v", err)
		}
	})

	t.Run("missing required $schema and wrong $schema version", func(t *testing.T) {
		dir := t.TempDir()
		writePluginFile(t, dir, "plugin.json", `{"name": "no-schema"}`)
		writePluginFile(t, dir, "mcp.json", `{"mcpServers":{"s1":{"type":"stdio","command":"npx"}}}`)
		_, err := InspectAgentPluginDir(dir, PluginImportOptions{})
		if err == nil || !strings.Contains(err.Error(), "$schema") {
			t.Fatalf("expected $schema validation error, got: %v", err)
		}

		writePluginFile(t, dir, "plugin.json", `{
  "$schema": "https://agent-plugins.org/schemas/2.0.0/plugin.schema.json",
  "name": "wrong-schema"
}`)
		_, err = InspectAgentPluginDir(dir, PluginImportOptions{})
		if err == nil || !strings.Contains(err.Error(), "unsupported_schema") && !strings.Contains(err.Error(), "2.0.0") {
			t.Fatalf("expected unsupported $schema error, got: %v", err)
		}
	})

	t.Run("unknown top-level and server fields in mcp.json", func(t *testing.T) {
		dir := t.TempDir()
		writePluginFile(t, dir, "plugin.json", `{
  "$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
  "name": "bad-mcp"
}`)
		writePluginFile(t, dir, "mcp.json", `{
  "extraTop": 123,
  "mcpServers": {
    "srv1": {
      "type": "stdio",
      "command": "npx",
      "shell": true
    }
  }
}`)
		_, err := InspectAgentPluginDir(dir, PluginImportOptions{})
		if err == nil || !strings.Contains(err.Error(), "extraTop") || !strings.Contains(err.Error(), "mcpServers.srv1.shell") {
			t.Fatalf("expected field-level errors for extraTop and mcpServers.srv1.shell, got: %v", err)
		}
	})

	t.Run("duplicate JSON key rejected", func(t *testing.T) {
		dir := t.TempDir()
		writePluginFile(t, dir, "plugin.json", `{
  "$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
  "name": "dup-one",
  "name": "dup-two"
}`)
		writePluginFile(t, dir, "mcp.json", `{"mcpServers":{"s1":{"type":"stdio","command":"npx"}}}`)
		_, err := InspectAgentPluginDir(dir, PluginImportOptions{})
		if err == nil || !strings.Contains(err.Error(), "duplicate field") {
			t.Fatalf("expected duplicate field error, got: %v", err)
		}
	})
}

func TestInspectAgentPluginDirSecurityBoundaries(t *testing.T) {
	basePluginJSON := `{
  "$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
  "name": "sec-test"
}`

	t.Run("plaintext secret in env rejected without leaking value", func(t *testing.T) {
		dir := t.TempDir()
		writePluginFile(t, dir, "plugin.json", basePluginJSON)
		const secret = "ghp_SUPER_SECRET_INLINE_VALUE_42"
		writePluginFile(t, dir, "mcp.json", `{
  "mcpServers": {
    "gh": {
      "type": "stdio",
      "command": "gh-mcp",
      "env": {
        "GITHUB_TOKEN": "`+secret+`"
      }
    }
  }
}`)
		_, err := InspectAgentPluginDir(dir, PluginImportOptions{})
		if err == nil {
			t.Fatalf("expected plaintext secret rejection")
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error message leaked plaintext secret: %v", err)
		}
		if !strings.Contains(err.Error(), "GITHUB_TOKEN") {
			t.Fatalf("expected field name GITHUB_TOKEN in error: %v", err)
		}
	})

	t.Run("forbidden DOROTHY_* env vars rejected", func(t *testing.T) {
		for _, envName := range []string{"DOROTHY_TOKEN", "DOROTHY_OWNER_TOKEN", "DOROTHY_HOME", "DOROTHY_INTERNAL"} {
			dir := t.TempDir()
			writePluginFile(t, dir, "plugin.json", basePluginJSON)
			writePluginFile(t, dir, "mcp.json", `{
  "mcpServers": {
    "gh": {
      "type": "stdio",
      "command": "gh-mcp",
      "env": {
        "`+envName+`": "${`+envName+`}"
      }
    }
  }
}`)
			_, err := InspectAgentPluginDir(dir, PluginImportOptions{})
			if err == nil || !strings.Contains(err.Error(), envName) {
				t.Fatalf("expected rejection for forbidden env %s, got: %v", envName, err)
			}
		}
	})

	t.Run("embedded credentials in URL and sensitive HTTP headers rejected without leaking secret", func(t *testing.T) {
		dir := t.TempDir()
		writePluginFile(t, dir, "plugin.json", basePluginJSON)
		const urlSecret = "url_pass_999"
		const hdrSecret = "Bearer sk-header-secret-777"
		writePluginFile(t, dir, "mcp.json", `{
  "mcpServers": {
    "remote-a": {
      "type": "streamable-http",
      "url": "https://user:`+urlSecret+`@api.example.com/mcp"
    },
    "remote-b": {
      "type": "streamable-http",
      "url": "https://api.example.com/mcp",
      "headers": {
        "Authorization": "`+hdrSecret+`"
      }
    }
  }
}`)
		_, err := InspectAgentPluginDir(dir, PluginImportOptions{})
		if err == nil {
			t.Fatalf("expected rejection for URL/header credentials")
		}
		if strings.Contains(err.Error(), urlSecret) || strings.Contains(err.Error(), hdrSecret) {
			t.Fatalf("error leaked secret credentials: %v", err)
		}
	})

	t.Run("path traversal and unsupported placeholders rejected", func(t *testing.T) {
		dir := t.TempDir()
		writePluginFile(t, dir, "plugin.json", basePluginJSON)
		writePluginFile(t, dir, "mcp.json", `{
  "mcpServers": {
    "escape-cmd": {
      "type": "stdio",
      "command": "../outside-bin"
    },
    "escape-arg": {
      "type": "stdio",
      "command": "node",
      "args": ["--config=${PLUGIN_ROOT}/../../etc/passwd"]
    },
    "bad-placeholder": {
      "type": "stdio",
      "command": "${CLAUDE_PLUGIN_ROOT}/server"
    }
  }
}`)
		_, err := InspectAgentPluginDir(dir, PluginImportOptions{})
		if err == nil {
			t.Fatalf("expected rejection for path traversal and unsupported placeholders")
		}
		var valErr *PluginImportValidationError
		if !errors.As(err, &valErr) || len(valErr.Issues) < 3 {
			t.Fatalf("expected at least 3 validation issues, got: %v", err)
		}
	})

	t.Run("reserved connection name rejected and resolvable via rename", func(t *testing.T) {
		dir := t.TempDir()
		writePluginFile(t, dir, "plugin.json", basePluginJSON)
		writePluginFile(t, dir, "mcp.json", `{
  "mcpServers": {
    "import-plugin": {
      "type": "stdio",
      "command": "npx"
    }
  }
}`)
		if _, err := InspectAgentPluginDir(dir, PluginImportOptions{}); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Fatalf("expected reserved name rejection for import-plugin, got: %v", err)
		}

		plan, err := InspectAgentPluginDir(dir, PluginImportOptions{
			Renames: map[string]string{"import-plugin": "my-mcp"},
		})
		if err != nil {
			t.Fatalf("expected rename to resolve reserved name conflict, got: %v", err)
		}
		if len(plan.Connections) != 1 || plan.Connections[0].Config.Name != "my-mcp" {
			t.Fatalf("unexpected renamed connection: %+v", plan.Connections)
		}
	})

	t.Run("intermediate directory symlink escape rejected", func(t *testing.T) {
		outside := t.TempDir()
		writePluginFile(t, outside, "bin/server", "stub")
		writePluginFile(t, outside, "secret.json", `{"secret":true}`)

		dir := t.TempDir()
		writePluginFile(t, dir, "plugin.json", basePluginJSON)

		linkDir := filepath.Join(dir, "sub")
		if err := os.Symlink(outside, linkDir); err != nil {
			if runtime.GOOS == "windows" {
				// Windows directory junctions do not require admin privileges and are resolved by os.Readlink.
				if out, jErr := exec.Command("cmd", "/c", "mklink", "/J", linkDir, outside).CombinedOutput(); jErr != nil {
					t.Skipf("directory symlink/junction creation unavailable on this Windows host: symlink=%v junction=%v (%s)", err, jErr, strings.TrimSpace(string(out)))
				}
			} else {
				t.Fatalf("os.Symlink dir: %v", err)
			}
		}

		// Case 1: existing regular file leaf under symlinked intermediate directory (`./sub/bin/server`)
		// + non-existent leaf under symlinked intermediate directory (`./sub/missing/tool`)
		// + cwd under symlinked intermediate directory (`./sub/bin`)
		// + ${PLUGIN_ROOT} arg and --config=${PLUGIN_ROOT}/... under symlinked intermediate directory.
		writePluginFile(t, dir, "mcp.json", `{
  "mcpServers": {
    "cmd-existing-leaf": {
      "type": "stdio",
      "command": "./sub/bin/server"
    },
    "cmd-missing-leaf": {
      "type": "stdio",
      "command": "./sub/missing/tool"
    },
    "cwd-escape": {
      "type": "stdio",
      "command": "npx",
      "cwd": "./sub/bin"
    },
    "arg-escape": {
      "type": "stdio",
      "command": "node",
      "args": ["${PLUGIN_ROOT}/sub/secret.json", "--config=${PLUGIN_ROOT}/sub/nonexistent.json"]
    }
  }
}`)

		_, err := InspectAgentPluginDir(dir, PluginImportOptions{})
		if err == nil {
			t.Fatalf("expected intermediate directory symlink escapes to be rejected")
		}
		var valErr *PluginImportValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("expected PluginImportValidationError, got %T: %v", err, err)
		}

		got := map[string]string{}
		for _, issue := range valErr.Issues {
			got[issue.Field] = issue.Code
		}
		wantFields := []string{
			"mcpServers.cmd-existing-leaf.command",
			"mcpServers.cmd-missing-leaf.command",
			"mcpServers.cwd-escape.cwd",
			"mcpServers.arg-escape.args[0]",
			"mcpServers.arg-escape.args[1]",
		}
		for _, wf := range wantFields {
			if got[wf] != "symlink_escape" {
				t.Fatalf("expected symlink_escape for %s, got %q (all issues: %+v)", wf, got[wf], valErr.Issues)
			}
		}
	})

	t.Run("symlinked plugin.json rejected", func(t *testing.T) {
		outside := t.TempDir()
		outsideManifest := writePluginFile(t, outside, "plugin.json", basePluginJSON)
		dir := t.TempDir()
		if err := os.Symlink(outsideManifest, filepath.Join(dir, "plugin.json")); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlink creation requires elevated privileges on this Windows host: %v", err)
			}
			t.Fatalf("os.Symlink: %v", err)
		}
		writePluginFile(t, dir, "mcp.json", `{"mcpServers":{"s1":{"type":"stdio","command":"npx"}}}`)

		_, err := InspectAgentPluginDir(dir, PluginImportOptions{})
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink rejection, got: %v", err)
		}
	})
}

func TestModelReservedCapabilityNameIncludesImportPlugin(t *testing.T) {
	if !model.IsReservedCapabilityName("import-plugin") {
		t.Fatalf("expected import-plugin to be reserved in model.ReservedAppVerbs")
	}
	mgr := NewManager(ManagerOptions{})
	_, err := mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:    "import-plugin",
		Kind:    model.CapabilityKindMCP,
		Command: "npx",
		Enabled: true,
	})
	if err == nil || err.Code != "name_conflict" {
		t.Fatalf("expected name_conflict registering import-plugin, got: %v", err)
	}
}
