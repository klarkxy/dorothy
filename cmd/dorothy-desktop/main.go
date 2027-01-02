// Command dorothy-desktop is the desktop application entrypoint for Dorothy.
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
	bbolterrors "go.etcd.io/bbolt/errors"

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
	attachRetryMax = 1500 * time.Millisecond
)

type cliOptions struct {
	dataDir       string
	dorothyBinDir string
	harness       string
	modelSlug     string
	effort        string
	magpieURL     string
	headless      bool
	smokeTrayDir  string
	renderDir     string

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

type connectedCore struct {
	bridge    ui.CoreBridge
	cfg       model.AppConfig
	attached  bool
	closeFunc func() error
}

// connectOrStartCore probes for an already-running local Dorothy Core first and
// attaches via RemoteBridge (so exiting the desktop detaches without stopping Core).
// Only when no healthy Core exists does it acquire the bbolt lock via StartLocal.
// If another process wins the startup race (bbolt/errors.ErrTimeout), it re-probes and
// attaches rather than creating a second authoritative Core (V2-45, V2-49).
func connectOrStartCore(ctx context.Context, dataDir, dorothyBinDir string, opts cliOptions) (*connectedCore, error) {
	kind := model.ClientKindDesktop
	if opts.headless {
		kind = model.ClientKindHeadless
	}

	attachExisting := func(info model.IPCInfo) (*connectedCore, error) {
		rb, err := ui.NewRemoteBridge(ctx, ui.RemoteBridgeOptions{
			DataDir: dataDir,
			Addr:    info.Addr,
			Token:   info.Token,
			Kind:    kind,
		})
		if err != nil {
			return nil, err
		}
		// Window startup needs only the resolved directory. NewRemoteBridge
		// already hydrated Core state, so avoid another full history read.
		cfg := model.AppConfig{DataDir: dataDir}
		return &connectedCore{
			bridge:    rb,
			cfg:       cfg,
			attached:  true,
			closeFunc: rb.Close,
		}, nil
	}

	if info, ok, err := ui.ProbeLocalCore(ctx, dataDir); err == nil && ok {
		if conn, attachErr := attachExisting(info); attachErr == nil {
			return conn, nil
		}
	}

	engine, cfg, err := core.StartLocal(ctx, core.LocalOptions{
		DataDir:       dataDir,
		DorothyBinDir: dorothyBinDir,
		PrepareConfig: func() (model.AppConfig, error) {
			return loadAndPrepareConfig(dataDir, opts)
		},
	})
	if err == nil {
		return &connectedCore{
			bridge:    engine,
			cfg:       cfg,
			attached:  false,
			closeFunc: engine.Close,
		}, nil
	}

	if errors.Is(err, bbolterrors.ErrTimeout) {
		deadline := time.Now().Add(attachRetryMax)
		for time.Now().Before(deadline) {
			if info, ok, pErr := ui.ProbeLocalCore(ctx, dataDir); pErr == nil && ok {
				if conn, attachErr := attachExisting(info); attachErr == nil {
					return conn, nil
				}
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
		return nil, fmt.Errorf("local Core data directory is locked by an unreachable instance (refusing to start a second Core): %w", err)
	}

	return nil, err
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
		_, _ = fmt.Fprintf(stderr, "dorothy-desktop: %v\n", err)
		return 2
	}

	dataDir, err := resolveDataDir(opts.dataDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dorothy-desktop: resolve data-dir: %v\n", err)
		return 1
	}

	dorothyBinDir := strings.TrimSpace(opts.dorothyBinDir)
	if dorothyBinDir == "" {
		dorothyBinDir = defaultDorothyBinDir()
	}

	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	conn, err := connectOrStartCore(ctx, dataDir, dorothyBinDir, opts)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dorothy-desktop: start core engine: %v\n", err)
		return 1
	}
	var closeOnce sync.Once
	closeConn := func() error {
		var closeErr error
		closeOnce.Do(func() {
			if conn.closeFunc != nil {
				closeErr = conn.closeFunc()
			}
		})
		return closeErr
	}
	defer func() {
		if closeErr := closeConn(); closeErr != nil {
			_, _ = fmt.Fprintf(stderr, "dorothy-desktop: close core connection: %v\n", closeErr)
		}
	}()

	switch {
	case opts.renderDir != "":
		if err := renderAllTabs(conn.bridge.Snapshot(), opts.renderDir, renderWidth, renderHeight); err != nil {
			_, _ = fmt.Fprintf(stderr, "dorothy-desktop: render tabs: %v\n", err)
			return 1
		}
		return 0

	case opts.headless:
		if err := runHeadless(ctx, conn.bridge, closeConn, stdin, stdout, stderr); err != nil {
			_, _ = fmt.Fprintf(stderr, "dorothy-desktop: headless mode error: %v\n", err)
			return 1
		}
		return 0

	case opts.smokeTrayDir != "":
		if err := runSmokeTray(ctx, conn.bridge, conn.cfg, opts.smokeTrayDir, stdout, stderr); err != nil {
			_, _ = fmt.Fprintf(stderr, "dorothy-desktop: smoke-tray failed: %v\n", err)
			return 1
		}
		return 0

	default:
		if err := runGUI(ctx, conn.bridge, conn.cfg); err != nil {
			_, _ = fmt.Fprintf(stderr, "dorothy-desktop: ui error: %v\n", err)
			return 1
		}
		return 0
	}
}

func parseFlags(args []string, stderr io.Writer) (cliOptions, bool, error) {
	var opts cliOptions
	fs := flag.NewFlagSet("dorothy-desktop", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fs.StringVar(&opts.dataDir, "data-dir", "", "Dorothy data directory (overrides DOROTHY_HOME and ~/.dorothy)")
	fs.StringVar(&opts.dorothyBinDir, "dorothy-bin-dir", "", "Directory containing dorothy CLI binary for ACP child PATH (defaults to executable dir)")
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
		_, _ = fmt.Fprintf(stderr, "dorothy-desktop: unexpected positional arguments: %v\n", fs.Args())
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

func defaultDorothyBinDir() string {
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

func runGUI(ctx context.Context, bridge ui.CoreBridge, cfg model.AppConfig) error {
	stopQuit := watchShutdownSignal(ctx)
	defer stopQuit()

	return ui.Run(bridge, ui.RunOptions{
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

func runHeadless(ctx context.Context, bridge ui.CoreBridge, closeConn func() error, stdin io.Reader, stdout, stderr io.Writer) error {
	evCh, unsub := bridge.Subscribe()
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

	writeSnapshot := func() error {
		snap, err := ui.FreshSnapshot(ctx, bridge)
		if err != nil {
			return fmt.Errorf("read Core snapshot: %w", err)
		}
		return writeEvent(model.Event{
			Kind: model.EventSnapshot, Seq: snap.LastEventSeq,
			InstanceID: snap.InstanceID, Timestamp: time.Now().UTC(), Snapshot: &snap,
		})
	}
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for ev := range evCh {
			var err error
			if ev.Kind == model.EventSnapshot && ev.Snapshot == nil {
				err = writeSnapshot()
			} else {
				err = writeEvent(ev)
			}
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "dorothy-desktop: write headless event: %v\n", err)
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
			// A piped one-shot reader can reach EOF before SSE delivers a
			// broadcast. Answer read requests directly and only to this caller.
			if cmd.Kind == model.CmdRequestSnapshot {
				if err := writeSnapshot(); err != nil {
					stdinDone <- err
					return
				}
				continue
			}
			if err := bridge.Send(cmd); err != nil {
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

	// Closing the connection drains and closes all subscriber channels so writerDone
	// flushes every event emitted prior to shutdown (or detaches cleanly when attached).
	var closeErr error
	if closeConn != nil {
		closeErr = closeConn()
	}
	<-writerDone

	if readErr != nil {
		return readErr
	}
	return closeErr
}

func runSmokeTray(ctx context.Context, bridge ui.CoreBridge, cfg model.AppConfig, outDir string, stdout, stderr io.Writer) error {
	cleanOutDir := filepath.Clean(outDir)
	if err := os.MkdirAll(cleanOutDir, 0o755); err != nil {
		return fmt.Errorf("create smoke output dir %q: %w", cleanOutDir, err)
	}

	stopQuit := watchShutdownSignal(ctx)
	defer stopQuit()

	var smokeMu sync.Mutex
	var smokeErr error
	smokeCompleted := false

	uiErr := ui.Run(bridge, ui.RunOptions{
		DataDir: cfg.DataDir,
		Title:   appTitle,
		Width:   renderWidth,
		Height:  renderHeight,
		SmokeScript: func(app *mygo.Application, win *mygo.Window, st *ui.State) {
			defer app.Quit()

			err := executeSmokeTray(bridge, cfg.DataDir, cleanOutDir, win, st, stdout)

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

func executeSmokeTray(bridge ui.CoreBridge, dataDir, outDir string, win *mygo.Window, st *ui.State, stdout io.Writer) error {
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

	snap := bridge.Snapshot()
	st.Hydrate(snap)
	win.Invalidate()

	if mygo.WebViewAvailable() {
		setSnap, openErr := st.OpenSystemApp(ui.SystemAppSettingsID)
		if openErr != nil {
			return recordSmokeFailure(outDir, summary, fmt.Errorf("open settings webview: %w", openErr))
		}
		win.Invalidate()
		waitUntil(5*time.Second, func() bool {
			cur, ok := st.Sidebar().PanelForViewID(setSnap.ViewID)
			return ok && (cur.Status == ui.ViewStatusReady || cur.Status == ui.ViewStatusDegraded || cur.LastError != "")
		})
		cur, ok := st.Sidebar().PanelForViewID(setSnap.ViewID)
		if !ok || cur.Status != ui.ViewStatusReady || cur.LastError != "" {
			return recordSmokeFailure(outDir, summary, fmt.Errorf("settings webview not ready: ok=%t status=%q err=%q degraded=%q", ok, cur.Status, cur.LastError, cur.DegradedReason))
		}
		res, evalErr := st.Sidebar().EvalView(cur.ViewID, cur.NavEpoch, cur.Origin, `document.body && document.body.getAttribute("data-system-app") + ":" + (typeof window.mygo === "object")`)
		if evalErr != nil {
			return recordSmokeFailure(outDir, summary, fmt.Errorf("eval settings webview: %w", evalErr))
		}
		gotEval := strings.TrimSpace(fmt.Sprint(res))
		if gotEval != "system-settings:true" {
			return recordSmokeFailure(outDir, summary, fmt.Errorf("unexpected settings webview eval result: got %q want %q", gotEval, "system-settings:true"))
		}
		_, _ = fmt.Fprintf(stdout, "settings_webview status=%s url=%s eval=%s\n", cur.Status, cur.CurrentURL, gotEval)
		st.Sidebar().CloseAll()
		win.Invalidate()
	}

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
	_, _ = fmt.Fprintf(stdout, "after_close visible=%t destroyed=%t\n", summary.AfterClose.Visible, summary.AfterClose.Destroyed)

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
	_, _ = fmt.Fprintf(stdout, "after_show visible=%t destroyed=%t\n", summary.AfterShow.Visible, summary.AfterShow.Destroyed)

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
