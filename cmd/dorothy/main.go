// Command dorothy is the desktop application entrypoint for Dorothy.
// It wires internal/core.Engine and internal/ui.Run, and also provides
// headless JSON-lines and automated rendering/tray-smoke modes.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image/png"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/egoist/mygo"
	mygoui "github.com/egoist/mygo/ui"

	"dorothy/internal/core"
	"dorothy/internal/model"
	"dorothy/internal/ui"
)

const (
	appTitle       = "Dorothy"
	renderWidth    = 460
	renderHeight   = 780
	smokePollStep  = 25 * time.Millisecond
	smokePollLimit = 2 * time.Second
)

type cliOptions struct {
	dataDir      string
	doroBinDir   string
	harness      string
	modelSlug    string
	effort       string
	magpieURL    string
	headless     bool
	smokeTrayDir string
	renderDir    string

	setFlags map[string]bool
}

type trayWindowState struct {
	Visible   bool `json:"visible"`
	Destroyed bool `json:"destroyed"`
}

type traySmokeSummary struct {
	DataDir      string          `json:"data_dir"`
	OutputDir    string          `json:"output_dir"`
	RenderedTabs []string        `json:"rendered_tabs"`
	TrayActive   bool            `json:"tray_active"`
	AfterClose   trayWindowState `json:"after_close"`
	AfterShow    trayWindowState `json:"after_show"`
	Passed       bool            `json:"passed"`
	Error        string          `json:"error,omitempty"`
	Timestamp    time.Time       `json:"timestamp"`
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	opts, showHelp, err := parseFlags(args, stderr)
	if err != nil {
		return 2
	}
	if showHelp {
		return 0
	}

	if err := validateOptions(opts); err != nil {
		fmt.Fprintf(stderr, "dorothy: %v\n", err)
		return 2
	}

	dataDir, err := resolveDataDir(opts.dataDir)
	if err != nil {
		fmt.Fprintf(stderr, "dorothy: resolve data-dir: %v\n", err)
		return 1
	}

	cfg, err := loadAndPrepareConfig(dataDir, opts)
	if err != nil {
		fmt.Fprintf(stderr, "dorothy: %v\n", err)
		return 1
	}

	doroBinDir := strings.TrimSpace(opts.doroBinDir)
	if doroBinDir == "" {
		doroBinDir = defaultDoroBinDir()
	}

	engine, err := core.NewEngine(core.EngineOptions{
		Config:     cfg,
		ConfigPath: filepath.Join(dataDir, "config.json"),
		DoroBinDir: doroBinDir,
	})
	if err != nil {
		fmt.Fprintf(stderr, "dorothy: initialize core engine: %v\n", err)
		return 1
	}

	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	if err := engine.Start(ctx); err != nil {
		fmt.Fprintf(stderr, "dorothy: start core engine: %v\n", err)
		return 1
	}
	defer func() {
		if closeErr := engine.Close(); closeErr != nil {
			fmt.Fprintf(stderr, "dorothy: close core engine: %v\n", closeErr)
		}
	}()

	switch {
	case opts.renderDir != "":
		if err := renderAllTabs(engine.Snapshot(), opts.renderDir, renderWidth, renderHeight); err != nil {
			fmt.Fprintf(stderr, "dorothy: render tabs: %v\n", err)
			return 1
		}
		return 0

	case opts.headless:
		if err := runHeadless(ctx, engine, stdin, stdout, stderr); err != nil {
			fmt.Fprintf(stderr, "dorothy: headless mode error: %v\n", err)
			return 1
		}
		return 0

	case opts.smokeTrayDir != "":
		if err := runSmokeTray(ctx, engine, cfg, opts.smokeTrayDir, stdout, stderr); err != nil {
			fmt.Fprintf(stderr, "dorothy: smoke-tray failed: %v\n", err)
			return 1
		}
		return 0

	default:
		if err := runGUI(ctx, engine, cfg); err != nil {
			fmt.Fprintf(stderr, "dorothy: ui error: %v\n", err)
			return 1
		}
		return 0
	}
}

func parseFlags(args []string, stderr io.Writer) (cliOptions, bool, error) {
	var opts cliOptions
	fs := flag.NewFlagSet("dorothy", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fs.StringVar(&opts.dataDir, "data-dir", "", "Dorothy data directory (overrides DOROTHY_HOME and ~/.dorothy)")
	fs.StringVar(&opts.doroBinDir, "doro-bin-dir", "", "Directory containing doro binary for ACP child PATH (defaults to executable dir)")
	fs.StringVar(&opts.harness, "harness", "", "Startup harness override (e.g. claude|codex|opencode|gemini|kimi|agy|custom)")
	fs.StringVar(&opts.modelSlug, "model", "", "Startup model slug override")
	fs.StringVar(&opts.effort, "effort", "", "Startup reasoning effort override")
	fs.StringVar(&opts.magpieURL, "magpie-url", "", "Startup Magpie gateway URL override")
	fs.BoolVar(&opts.headless, "headless", false, "Run Core engine without GUI window (JSON-lines commands on stdin, events on stdout)")
	fs.StringVar(&opts.smokeTrayDir, "smoke-tray", "", "Run live GUI + tray persistence smoke check and render view PNGs into directory")
	fs.StringVar(&opts.renderDir, "render-tabs", "", "Render view PNGs (chat, memory, reminders, settings, agents) from data-dir snapshot into directory and exit")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return opts, true, nil
		}
		return opts, false, err
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "dorothy: unexpected positional arguments: %v\n", fs.Args())
		return opts, false, errors.New("unexpected positional arguments")
	}

	opts.setFlags = make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		opts.setFlags[f.Name] = true
	})
	return opts, false, nil
}

func validateOptions(opts cliOptions) error {
	modes := 0
	if opts.headless {
		modes++
	}
	if strings.TrimSpace(opts.smokeTrayDir) != "" {
		modes++
	}
	if strings.TrimSpace(opts.renderDir) != "" {
		modes++
	}
	if modes > 1 {
		return errors.New("--headless, --smoke-tray, and --render-tabs are mutually exclusive")
	}

	if opts.setFlags["harness"] {
		switch model.HarnessKind(strings.TrimSpace(opts.harness)) {
		case model.HarnessClaude,
			model.HarnessCodex,
			model.HarnessOpenCode,
			model.HarnessCustom,
			model.HarnessGemini,
			model.HarnessKimi,
			model.HarnessAgy,
			model.HarnessCursor,
			model.HarnessCopilot,
			model.HarnessDevin,
			model.HarnessQwen,
			model.HarnessCline,
			model.HarnessKilo,
			model.HarnessGoose,
			model.HarnessGrok,
			model.HarnessMiniMax,
			model.HarnessGLM,
			model.HarnessKiro,
			model.HarnessAuggie,
			model.HarnessVibe,
			model.HarnessJunie,
			model.HarnessIFlow,
			model.HarnessCodeBuddy,
			model.HarnessQoder:
		default:
			return fmt.Errorf("invalid --harness %q", opts.harness)
		}
	}
	return nil
}

func resolveDataDir(explicit string) (string, error) {
	chosen := strings.TrimSpace(explicit)
	if chosen == "" {
		chosen = strings.TrimSpace(os.Getenv("DOROTHY_HOME"))
	}
	if chosen == "" {
		if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
			chosen = filepath.Join(home, ".dorothy")
		} else {
			chosen = filepath.Join(os.TempDir(), "dorothy")
		}
	}
	clean := filepath.Clean(chosen)
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}
	if err := os.MkdirAll(clean, 0o755); err != nil {
		return "", fmt.Errorf("create data directory %q: %w", clean, err)
	}
	return clean, nil
}

func defaultDoroBinDir() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Dir(exe)
}

func loadAndPrepareConfig(dataDir string, opts cliOptions) (model.AppConfig, error) {
	cfgPath := filepath.Join(dataDir, "config.json")
	_, statErr := os.Stat(cfgPath)
	configMissing := errors.Is(statErr, os.ErrNotExist)

	cfg, err := model.LoadConfig(cfgPath)
	if err != nil {
		return model.AppConfig{}, err
	}

	cfg.DataDir = dataDir
	if strings.TrimSpace(cfg.WorkspaceDir) == "" {
		cfg.WorkspaceDir = filepath.Join(dataDir, "workspace")
	}

	overridden := false
	if opts.setFlags["harness"] {
		cfg.Harness.Kind = model.HarnessKind(strings.TrimSpace(opts.harness))
		overridden = true
	}
	if opts.setFlags["model"] {
		cfg.Harness.Model = strings.TrimSpace(opts.modelSlug)
		overridden = true
	}
	if opts.setFlags["effort"] {
		cfg.Harness.Effort = strings.TrimSpace(opts.effort)
		overridden = true
	}
	if opts.setFlags["magpie-url"] {
		cfg.Harness.MagpieURL = strings.TrimSpace(opts.magpieURL)
		overridden = true
	}

	if configMissing || overridden {
		if err := model.SaveConfig(cfgPath, cfg); err != nil {
			return model.AppConfig{}, err
		}
	}
	return cfg, nil
}

func runGUI(ctx context.Context, engine *core.Engine, cfg model.AppConfig) error {
	stopQuit := watchShutdownSignal(ctx)
	defer stopQuit()

	return ui.Run(engine, ui.RunOptions{
		DataDir: cfg.DataDir,
		Title:   appTitle,
	})
}

func watchShutdownSignal(ctx context.Context) func() {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			mygo.App.Quit()
		case <-done:
		}
	}()
	return func() {
		close(done)
	}
}

func runHeadless(ctx context.Context, engine *core.Engine, stdin io.Reader, stdout, stderr io.Writer) error {
	evCh, unsub := engine.Subscribe()
	defer unsub()

	var writeMu sync.Mutex
	writeEvent := func(ev model.Event) error {
		data, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		if _, err := stdout.Write(append(data, '\n')); err != nil {
			return err
		}
		return nil
	}

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for ev := range evCh {
			if err := writeEvent(ev); err != nil {
				fmt.Fprintf(stderr, "dorothy: write headless event: %v\n", err)
				return
			}
		}
	}()

	stdinDone := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(stdin)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			var cmd model.Command
			if err := json.Unmarshal([]byte(line), &cmd); err != nil {
				_ = writeEvent(model.Event{
					Kind:      model.EventError,
					Timestamp: time.Now().UTC(),
					Error:     fmt.Sprintf("invalid command JSON: %v", err),
				})
				continue
			}
			if err := engine.Send(cmd); err != nil {
				_ = writeEvent(model.Event{
					Kind:      model.EventError,
					Timestamp: time.Now().UTC(),
					Error:     err.Error(),
				})
			}
		}
		stdinDone <- scanner.Err()
	}()

	var readErr error
	select {
	case readErr = <-stdinDone:
	case <-ctx.Done():
	}

	// Closing the engine drains and closes all subscriber channels so writerDone
	// flushes every event emitted prior to shutdown.
	closeErr := engine.Close()
	<-writerDone

	if readErr != nil {
		return readErr
	}
	return closeErr
}

func runSmokeTray(ctx context.Context, engine *core.Engine, cfg model.AppConfig, outDir string, stdout, stderr io.Writer) error {
	cleanOutDir := filepath.Clean(outDir)
	if err := os.MkdirAll(cleanOutDir, 0o755); err != nil {
		return fmt.Errorf("create smoke output dir %q: %w", cleanOutDir, err)
	}

	stopQuit := watchShutdownSignal(ctx)
	defer stopQuit()

	var smokeMu sync.Mutex
	var smokeErr error
	smokeCompleted := false

	uiErr := ui.Run(engine, ui.RunOptions{
		DataDir: cfg.DataDir,
		Title:   appTitle,
		Width:   renderWidth,
		Height:  renderHeight,
		SmokeScript: func(app *mygo.Application, win *mygo.Window, st *ui.State) {
			defer app.Quit()

			err := executeSmokeTray(engine, cfg.DataDir, cleanOutDir, win, st, stdout)

			smokeMu.Lock()
			smokeErr = err
			smokeCompleted = true
			smokeMu.Unlock()
		},
	})

	smokeMu.Lock()
	err := smokeErr
	done := smokeCompleted
	smokeMu.Unlock()

	if uiErr != nil {
		return uiErr
	}
	if !done {
		return errors.New("smoke script did not run")
	}
	return err
}

func executeSmokeTray(engine *core.Engine, dataDir, outDir string, win *mygo.Window, st *ui.State, stdout io.Writer) error {
	summary := traySmokeSummary{
		DataDir:   dataDir,
		OutputDir: outDir,
		Timestamp: time.Now().UTC(),
	}

	// Wait for the native window to appear and hydrate with the live Engine snapshot.
	waitUntil(smokePollLimit, func() bool {
		return win.IsVisible() || win.IsDestroyed()
	})
	if win.IsDestroyed() {
		return recordSmokeFailure(outDir, summary, errors.New("window destroyed before smoke check"))
	}

	snap := engine.Snapshot()
	st.Hydrate(snap)
	win.Invalidate()

	if err := renderAllTabs(snap, outDir, renderWidth, renderHeight); err != nil {
		return recordSmokeFailure(outDir, summary, fmt.Errorf("render tabs: %w", err))
	}
	summary.RenderedTabs = []string{
		string(ui.TabChat) + ".png",
		string(ui.TabMemory) + ".png",
		string(ui.TabReminders) + ".png",
		string(ui.TabSettings) + ".png",
		string(ui.TabAgents) + ".png",
	}

	// Trigger a native close event; with an active system tray, ui.Run intercepts
	// OnClose to hide the window without destroying it.
	win.Close()
	waitUntil(smokePollLimit, func() bool {
		return !win.IsVisible() || win.IsDestroyed()
	})

	summary.AfterClose = trayWindowState{
		Visible:   win.IsVisible(),
		Destroyed: win.IsDestroyed(),
	}
	fmt.Fprintf(stdout, "after_close visible=%t destroyed=%t\n", summary.AfterClose.Visible, summary.AfterClose.Destroyed)

	if summary.AfterClose.Destroyed {
		// On platforms where mygo tray is unsupported (e.g. headless Linux), OnClose
		// falls back to closing the window cleanly instead of hiding to tray.
		summary.TrayActive = false
		return recordSmokeFailure(outDir, summary, errors.New("window was destroyed on close (tray persistence inactive)"))
	}
	summary.TrayActive = true
	if summary.AfterClose.Visible {
		return recordSmokeFailure(outDir, summary, fmt.Errorf("expected hidden window after close, got visible=%t destroyed=%t", summary.AfterClose.Visible, summary.AfterClose.Destroyed))
	}

	time.Sleep(200 * time.Millisecond)

	win.Show()
	waitUntil(smokePollLimit, func() bool {
		return win.IsVisible() || win.IsDestroyed()
	})

	summary.AfterShow = trayWindowState{
		Visible:   win.IsVisible(),
		Destroyed: win.IsDestroyed(),
	}
	fmt.Fprintf(stdout, "after_show visible=%t destroyed=%t\n", summary.AfterShow.Visible, summary.AfterShow.Destroyed)

	if !summary.AfterShow.Visible || summary.AfterShow.Destroyed {
		return recordSmokeFailure(outDir, summary, fmt.Errorf("expected visible non-destroyed window after show, got visible=%t destroyed=%t", summary.AfterShow.Visible, summary.AfterShow.Destroyed))
	}

	summary.Passed = true
	if err := writeTraySmokeJSON(filepath.Join(outDir, "tray-smoke.json"), summary); err != nil {
		return err
	}
	return nil
}

func recordSmokeFailure(outDir string, summary traySmokeSummary, cause error) error {
	summary.Passed = false
	summary.Error = cause.Error()
	_ = writeTraySmokeJSON(filepath.Join(outDir, "tray-smoke.json"), summary)
	return cause
}

func writeTraySmokeJSON(path string, summary traySmokeSummary) error {
	data, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal tray-smoke.json: %w", err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("write %q: %w", path, err)
	}
	return nil
}

func waitUntil(timeout time.Duration, cond func() bool) {
	deadline := time.Now().Add(timeout)
	for {
		if cond() || time.Now().After(deadline) {
			return
		}
		time.Sleep(smokePollStep)
	}
}

func renderAllTabs(snap model.StateSnapshot, outDir string, width, height int) error {
	cleanOut := filepath.Clean(outDir)
	if err := os.MkdirAll(cleanOut, 0o755); err != nil {
		return fmt.Errorf("create render dir %q: %w", cleanOut, err)
	}

	for _, tab := range []ui.Tab{ui.TabChat, ui.TabReminders, ui.TabSettings, ui.TabAgents} {
		outPath := filepath.Join(cleanOut, string(tab)+".png")
		if err := ui.RenderViewPNG(snap, tab, width, height, outPath); err != nil {
			return fmt.Errorf("render %s: %w", tab, err)
		}
	}

	memPath := filepath.Join(cleanOut, string(ui.TabMemory)+".png")
	firstCogID := firstActiveCognitionID(snap.Cognitions)
	if firstCogID == "" {
		if err := ui.RenderViewPNG(snap, ui.TabMemory, width, height, memPath); err != nil {
			return fmt.Errorf("render %s: %w", ui.TabMemory, err)
		}
		return nil
	}

	return renderMemoryTabWithExpanded(snap, firstCogID, width, height, memPath)
}

func firstActiveCognitionID(cognitions []model.Cognition) string {
	for _, c := range cognitions {
		if c.Active && strings.TrimSpace(c.ID) != "" {
			return c.ID
		}
	}
	for _, c := range cognitions {
		if strings.TrimSpace(c.ID) != "" {
			return c.ID
		}
	}
	return ""
}

func renderMemoryTabWithExpanded(snap model.StateSnapshot, cognitionID string, width, height int, outPath string) error {
	st := ui.NewStateFromSnapshot(snap, ui.TabMemory)
	st.SetExpandedCognition(cognitionID)

	img := mygoui.Render(st.Render, width, height, 1)

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return fmt.Errorf("encode memory PNG: %w", err)
	}
	if err := os.WriteFile(outPath, buf.Bytes(), 0o644); err != nil {
		return fmt.Errorf("write memory PNG %q: %w", outPath, err)
	}
	return nil
}
