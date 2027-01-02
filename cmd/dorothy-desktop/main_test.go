package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dorothy/internal/core"
	"dorothy/internal/model"
	"dorothy/internal/storage"
	"dorothy/internal/ui"
)

func TestResolveDataDirAndConfigOverrides(t *testing.T) {
	homeDir := filepath.Join(t.TempDir(), "from-env")
	t.Setenv("DOROTHY_HOME", homeDir)

	resolvedEnv, err := resolveDataDir("")
	if err != nil {
		t.Fatalf("resolveDataDir(env): %v", err)
	}
	if resolvedEnv != filepath.Clean(homeDir) {
		t.Fatalf("expected DOROTHY_HOME %q, got %q", homeDir, resolvedEnv)
	}

	explicitDir := filepath.Join(t.TempDir(), "explicit")
	resolvedExplicit, err := resolveDataDir(explicitDir)
	if err != nil {
		t.Fatalf("resolveDataDir(explicit): %v", err)
	}
	if resolvedExplicit != filepath.Clean(explicitDir) {
		t.Fatalf("expected explicit dir %q, got %q", explicitDir, resolvedExplicit)
	}

	opts, _, err := parseFlags([]string{
		"--data-dir", explicitDir,
		"--harness", "codex",
		"--model", "gpt-5.4",
		"--effort", "medium",
		"--magpie-url", "https://magpie.local/v1",
	}, io.Discard)
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if err := validateOptions(opts); err != nil {
		t.Fatalf("validateOptions: %v", err)
	}

	cfg, err := loadAndPrepareConfig(resolvedExplicit, opts)
	if err != nil {
		t.Fatalf("loadAndPrepareConfig: %v", err)
	}
	if cfg.Harness.Kind != model.HarnessCodex || cfg.Harness.Model != "gpt-5.4" || cfg.Harness.Effort != "medium" || cfg.Harness.MagpieURL != "https://magpie.local/v1" {
		t.Fatalf("unexpected overridden harness config: %+v", cfg.Harness)
	}

	loaded, err := model.LoadConfig(filepath.Join(resolvedExplicit, "config.json"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if loaded.Harness.Kind != model.HarnessCodex || loaded.Harness.Model != "gpt-5.4" {
		t.Fatalf("expected saved overrides in config.json, got %+v", loaded.Harness)
	}

	// Running again without overrides should preserve persisted config.
	plainOpts, _, err := parseFlags([]string{"--data-dir", explicitDir}, io.Discard)
	if err != nil {
		t.Fatalf("parseFlags plain: %v", err)
	}
	preserved, err := loadAndPrepareConfig(resolvedExplicit, plainOpts)
	if err != nil {
		t.Fatalf("loadAndPrepareConfig plain: %v", err)
	}
	if preserved.Harness.Kind != model.HarnessCodex || preserved.Harness.Model != "gpt-5.4" {
		t.Fatalf("expected persisted config preserved, got %+v", preserved.Harness)
	}
}

func TestFlagValidationErrors(t *testing.T) {
	var errBuf bytes.Buffer
	code := run([]string{"--harness", "unknown-agent"}, strings.NewReader(""), io.Discard, &errBuf)
	if code != 2 {
		t.Fatalf("expected exit 2 for invalid --harness, got %d (stderr=%q)", code, errBuf.String())
	}
	if !strings.HasPrefix(errBuf.String(), "dorothy-desktop: ") {
		t.Fatalf("expected dorothy-desktop stderr prefix, got %q", errBuf.String())
	}

	errBuf.Reset()
	code = run([]string{"--headless", "--render-tabs", t.TempDir()}, strings.NewReader(""), io.Discard, &errBuf)
	if code != 2 {
		t.Fatalf("expected exit 2 for conflicting modes, got %d (stderr=%q)", code, errBuf.String())
	}
	if !strings.HasPrefix(errBuf.String(), "dorothy-desktop: ") {
		t.Fatalf("expected dorothy-desktop stderr prefix, got %q", errBuf.String())
	}
}

func TestHeadlessModeCommandsAndEOF(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "headless-data")
	dorothyBinDir := t.TempDir()

	fireAt := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	cmds := []string{
		`{"kind":"request_snapshot"}`,
		`{"kind":"add_cognition","text":"主人偏好先给结论再给细节","reason":"测试"}`,
		func() string {
			b, _ := json.Marshal(model.Command{
				Kind:   model.CmdAddReminder,
				Text:   "喝水",
				FireAt: &fireAt,
			})
			return string(b)
		}(),
		`{not-valid-json`,
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	code := run(
		[]string{
			"--data-dir", dataDir,
			"--dorothy-bin-dir", dorothyBinDir,
			"--headless",
		},
		strings.NewReader(strings.Join(cmds, "\n")+"\n"),
		&stdoutBuf,
		&stderrBuf,
	)
	if code != 0 {
		t.Fatalf("headless run failed with code %d, stderr=%s", code, stderrBuf.String())
	}

	// Verify ipc.json was cleaned up on engine.Close().
	if _, err := os.Stat(filepath.Join(dataDir, "ipc.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ipc.json removed on clean shutdown, stat err=%v", err)
	}

	var seenKinds = make(map[model.EventKind]int)
	lines := strings.Split(strings.TrimSpace(stdoutBuf.String()), "\n")
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev model.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("invalid JSON event line %q: %v", line, err)
		}
		seenKinds[ev.Kind]++
	}

	for _, want := range []model.EventKind{
		model.EventSnapshot,
		model.EventMemoryChanged,
		model.EventReminderChanged,
		model.EventError,
	} {
		if seenKinds[want] == 0 {
			t.Fatalf("expected at least one %q event in headless stdout; got kinds=%v\nraw=%s", want, seenKinds, stdoutBuf.String())
		}
	}
}

func TestRenderTabsWithExpandedCognitionHistory(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "render-data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("mkdir dataDir: %v", err)
	}

	historyLog, err := storage.NewHistoryLog(filepath.Join(dataDir, "history"))
	if err != nil {
		t.Fatalf("NewHistoryLog: %v", err)
	}
	msg1, err := historyLog.Append(model.SpeakerMaster, "汇报进度请先说结论。", "seg-1", "")
	if err != nil {
		t.Fatalf("Append master: %v", err)
	}
	if _, err := historyLog.Append(model.SpeakerDot, "收到，主人。以后汇报都会**先说结论**。", "seg-1", ""); err != nil {
		t.Fatalf("Append dot: %v", err)
	}

	store, err := storage.Open(filepath.Join(dataDir, "dorothy.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	if _, err := store.AddAgreement("汇报先给结论", msg1.ID, msg1.Text); err != nil {
		t.Fatalf("AddAgreement: %v", err)
	}
	cog, err := store.AddCognition("主人喜欢简洁直接的汇报风格。", "初始记录", "dot", true)
	if err != nil {
		t.Fatalf("AddCognition: %v", err)
	}
	if _, err := store.UpdateCognition(cog.ID, "主人喜欢先给一句话结论，再给最多三条要点。", "沟通后细化", "dream", nil); err != nil {
		t.Fatalf("UpdateCognition: %v", err)
	}
	if _, err := store.AddReminder("检查构建状态", time.Now().Add(time.Hour), ""); err != nil {
		t.Fatalf("AddReminder: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	outDir := filepath.Join(t.TempDir(), "tabs")
	var stderrBuf bytes.Buffer
	code := run([]string{"--data-dir", dataDir, "--render-tabs", outDir}, strings.NewReader(""), io.Discard, &stderrBuf)
	if code != 0 {
		t.Fatalf("--render-tabs failed with code %d: %s", code, stderrBuf.String())
	}

	for _, name := range []string{"chat.png", "memory.png", "reminders.png", "settings.png", "agents.png"} {
		path := filepath.Join(outDir, name)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		cfg, err := png.DecodeConfig(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("decode PNG %s: %v", path, err)
		}
		if cfg.Width != renderWidth || cfg.Height != renderHeight {
			t.Fatalf("%s dimensions = %dx%d, want %dx%d", name, cfg.Width, cfg.Height, renderWidth, renderHeight)
		}
	}

	// Verify memory.png actually differs from collapsed RenderViewPNG (proving version history expanded).
	collapsedPath := filepath.Join(t.TempDir(), "collapsed-memory.png")
	if err := ui.RenderViewPNG(model.StateSnapshot{
		Config: model.DefaultConfig(dataDir),
		Cognitions: []model.Cognition{
			{
				ID:      cog.ID,
				Text:    "主人喜欢先给一句话结论，再给最多三条要点。",
				Version: 2,
				Pinned:  true,
				Active:  true,
				History: []model.CognitionVersion{
					{Version: 1, Text: "主人喜欢简洁直接的汇报风格。", Reason: "初始记录"},
					{Version: 2, Text: "主人喜欢先给一句话结论，再给最多三条要点。", Reason: "沟通后细化"},
				},
			},
		},
	}, ui.TabMemory, renderWidth, renderHeight, collapsedPath); err != nil {
		t.Fatalf("RenderViewPNG collapsed: %v", err)
	}
	expandedBytes, _ := os.ReadFile(filepath.Join(outDir, "memory.png"))
	collapsedBytes, _ := os.ReadFile(collapsedPath)
	if bytes.Equal(expandedBytes, collapsedBytes) {
		t.Fatalf("expected expanded memory.png to differ from collapsed render")
	}
}

func TestDesktopAttachFirstLeavesExistingCoreRunning(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "shared-core")
	eng, _, err := core.StartLocal(t.Context(), core.LocalOptions{
		DataDir:    dataDir,
		Standalone: true,
		OwnerToken: strings.Repeat("5", 64),
	})
	if err != nil {
		t.Fatalf("StartLocal: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Launching dorothy --headless against the same data-dir must attach to the
	// already-running Core instead of failing on bbolt lock or starting a second Core (V2-45).
	var stdoutBuf, stderrBuf bytes.Buffer
	code := run(
		[]string{"--data-dir", dataDir, "--headless"},
		strings.NewReader(`{"kind":"request_snapshot"}`+"\n"),
		&stdoutBuf,
		&stderrBuf,
	)
	if code != 0 {
		t.Fatalf("attached headless run failed with code %d, stderr=%s", code, stderrBuf.String())
	}

	// Exiting dorothy must ONLY detach; the existing Core and ipc.json MUST remain alive (V2-45, V2-49).
	select {
	case <-eng.Done():
		t.Fatal("detaching attached dorothy client unexpectedly stopped existing Core")
	default:
	}
	if _, err := os.Stat(filepath.Join(dataDir, "ipc.json")); err != nil {
		t.Fatalf("expected ipc.json to remain intact for running Core, stat err=%v", err)
	}
	if !strings.Contains(stdoutBuf.String(), eng.InstanceID()) {
		t.Fatalf("expected attached client output to reference existing Core instance %q, got:\n%s", eng.InstanceID(), stdoutBuf.String())
	}
}
