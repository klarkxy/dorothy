package acpclient

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"dorothy/internal/model"
)

func writeFakeExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	fullName := name
	if runtime.GOOS == "windows" && filepath.Ext(fullName) == "" {
		fullName += ".exe"
	}
	p := filepath.Join(dir, fullName)
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write fake executable %s: %v", p, err)
	}
	return p
}

func setupDiscoveryBenchmarkEnv(tb testing.TB, pathCount int) string {
	tb.Helper()

	root := tb.TempDir()
	homeDir := filepath.Join(root, "home")
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		tb.Fatalf("mkdir home: %v", err)
	}

	pathDirs := make([]string, 0, pathCount)
	for i := 0; i < pathCount; i++ {
		dir := filepath.Join(root, fmt.Sprintf("bin-%02d", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			tb.Fatalf("mkdir path dir %d: %v", i, err)
		}
		pathDirs = append(pathDirs, dir)
	}

	// Install 1 built-in agent binary in the middle of PATH.
	binName := "gemini"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	installedBin := filepath.Join(pathDirs[pathCount/2], binName)
	if err := os.WriteFile(installedBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		tb.Fatalf("write fake binary: %v", err)
	}

	tb.Setenv("HOME", homeDir)
	if runtime.GOOS == "windows" {
		tb.Setenv("USERPROFILE", homeDir)
	}
	tb.Setenv("PATH", strings.Join(pathDirs, string(os.PathListSeparator)))

	agentsDir := filepath.Join(root, "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		tb.Fatalf("mkdir agentsDir: %v", err)
	}
	return agentsDir
}

func TestDiscoverAgentsInDirResolutionParity(t *testing.T) {
	root := t.TempDir()
	homeDir := filepath.Join(root, "home")
	pathDir1 := filepath.Join(root, "path1")
	pathDir2 := filepath.Join(root, "path2")
	extraLocalBin := filepath.Join(homeDir, ".local", "bin")
	customAbsDir := filepath.Join(root, "abs-tools")
	customTildeDir := filepath.Join(homeDir, "my-tools")

	// Primary command in PATH (also present in extra dir to verify PATH precedence).
	geminiInPath := writeFakeExecutable(t, pathDir1, "gemini")
	_ = writeFakeExecutable(t, extraLocalBin, "gemini")

	// Fallback command for claude in second PATH directory.
	claudeFallback := writeFakeExecutable(t, pathDir2, "claude-code-acp")

	// Binary only in extra CLI install directory (~/.local/bin).
	codexInExtra := writeFakeExecutable(t, extraLocalBin, "codex-acp")

	// Custom agent executables: bare PATH command, absolute slash path, and ~/path.
	customBare := writeFakeExecutable(t, pathDir2, "my-bare-agent")
	customAbs := writeFakeExecutable(t, customAbsDir, "my-abs-agent")
	customTilde := writeFakeExecutable(t, customTildeDir, "my-tilde-agent")

	t.Setenv("HOME", homeDir)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", homeDir)
	}
	// Include an empty PATH segment to verify it is safely skipped.
	sep := string(os.PathListSeparator)
	t.Setenv("PATH", sep+pathDir1+sep+""+sep+pathDir2)

	// Isolate searchDirs from fixed host directories (e.g. /opt/homebrew/bin,
	// /usr/local/bin, %APPDATA%, %LOCALAPPDATA%, %ProgramFiles%) so host-installed
	// binaries like goose or claude-agent-acp cannot interfere with assertions.
	origSearchDirs := searchDirsFn
	t.Cleanup(func() { searchDirsFn = origSearchDirs })
	cleanRoot := filepath.Clean(root)
	searchDirsFn = func() []string {
		var isolated []string
		for _, d := range origSearchDirs() {
			rel, err := filepath.Rel(cleanRoot, d)
			if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				isolated = append(isolated, d)
			}
		}
		return isolated
	}

	tildeCmd := "~/my-tools/" + filepath.Base(customTilde)
	customs := []model.CustomAgentConfig{
		{ID: "custom-bare", Name: "Bare", Command: "my-bare-agent", Args: []string{"--acp"}},
		{ID: "custom-abs", Name: "Abs", Command: customAbs},
		{ID: "custom-tilde", Name: "Tilde", Command: tildeCmd},
		{ID: "custom-missing", Name: "Missing", Command: "definitely-not-installed-xyz"},
	}

	agentsDir := filepath.Join(root, "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatalf("mkdir agentsDir: %v", err)
	}

	got, regErrs := DiscoverAgentsInDir(agentsDir, customs)
	if len(regErrs) != 0 {
		t.Fatalf("unexpected registry errors: %v", regErrs)
	}

	// Verify exact parity with DiscoverAgents.
	gotFromDiscoverAgents := DiscoverAgents(customs)
	if !reflect.DeepEqual(got, gotFromDiscoverAgents) {
		t.Fatalf("DiscoverAgents and DiscoverAgentsInDir diverged")
	}

	byID := make(map[string]model.DiscoveredAgent, len(got))
	for _, a := range got {
		byID[a.ID] = a
	}

	if a := byID["gemini"]; !a.Installed || a.Command != "gemini" || a.BinaryPath != geminiInPath {
		t.Fatalf("gemini resolution mismatch (expected PATH precedence %q): %+v", geminiInPath, a)
	}
	if a := byID["claude"]; !a.Installed || a.Command != "claude-code-acp" || a.BinaryPath != claudeFallback {
		t.Fatalf("claude fallback mismatch (expected %q): %+v", claudeFallback, a)
	}
	if a := byID["codex"]; !a.Installed || a.Command != "codex-acp" || a.BinaryPath != codexInExtra {
		t.Fatalf("codex extra-dir resolution mismatch (expected %q): %+v", codexInExtra, a)
	}
	if a := byID["goose"]; a.Installed || a.BinaryPath != "" {
		t.Fatalf("expected goose to be missing, got: %+v", a)
	}
	if a := byID["custom-bare"]; !a.Installed || a.BinaryPath != customBare {
		t.Fatalf("custom-bare mismatch (expected %q): %+v", customBare, a)
	}
	if a := byID["custom-abs"]; !a.Installed || a.BinaryPath != customAbs {
		t.Fatalf("custom-abs mismatch (expected %q): %+v", customAbs, a)
	}
	if a := byID["custom-tilde"]; !a.Installed || a.BinaryPath != customTilde {
		t.Fatalf("custom-tilde mismatch (expected %q): %+v", customTilde, a)
	}
	if a := byID["custom-missing"]; a.Installed || a.BinaryPath != "" {
		t.Fatalf("custom-missing should not be installed: %+v", a)
	}
}

func TestFindExecutableInDirsEdgeCases(t *testing.T) {
	dir := t.TempDir()
	bin := writeFakeExecutable(t, dir, "sample-tool")

	if got, ok := findExecutableInDirs("   ", []string{dir}); ok || got != "" {
		t.Fatalf("expected empty name to miss, got %q (%v)", got, ok)
	}
	if got, ok := findExecutableInDirs("sample-tool", []string{dir}); !ok || got != bin {
		t.Fatalf("findExecutableInDirs bare name = (%q, %v), want (%q, true)", got, ok, bin)
	}
	if got, ok := findExecutableInDirs(bin, nil); !ok || got != bin {
		t.Fatalf("findExecutableInDirs slash path = (%q, %v), want (%q, true)", got, ok, bin)
	}
	if got, ok := findExecutableInDirs(filepath.Join(dir, "missing-tool"), []string{dir}); ok || got != "" {
		t.Fatalf("expected missing slash path to fail, got (%q, %v)", got, ok)
	}
}

func TestDiscoverAgentsInDirComputesSearchDirsOnce(t *testing.T) {
	agentsDir := setupDiscoveryBenchmarkEnv(t, 5)

	orig := searchDirsFn
	t.Cleanup(func() { searchDirsFn = orig })

	calls := 0
	searchDirsFn = func() []string {
		calls++
		return orig()
	}

	customs := []model.CustomAgentConfig{
		{ID: "custom-a", Name: "A", Command: "nonexistent-a"},
		{ID: "custom-b", Name: "B", Command: "nonexistent-b"},
	}

	if _, errs := DiscoverAgentsInDir(agentsDir, customs); len(errs) != 0 {
		t.Fatalf("unexpected registry errors: %v", errs)
	}
	if calls != 1 {
		t.Fatalf("DiscoverAgentsInDir called searchDirs %d times, want 1", calls)
	}

	calls = 0
	_ = DiscoverAgents(customs)
	if calls != 1 {
		t.Fatalf("DiscoverAgents called searchDirs %d times, want 1", calls)
	}
}

func TestResolveCommandComputesSearchDirsOnce(t *testing.T) {
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	fallbackBin := writeFakeExecutable(t, binDir, "fallback-bin")

	t.Setenv("HOME", filepath.Join(root, "home"))
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", filepath.Join(root, "home"))
	}
	t.Setenv("PATH", binDir)

	orig := searchDirsFn
	t.Cleanup(func() { searchDirsFn = orig })

	calls := 0
	searchDirsFn = func() []string {
		calls++
		return orig()
	}

	profile := HarnessProfile{
		Kind:    model.HarnessCustom,
		Command: []string{"missing-primary", "--acp"},
		Fallbacks: [][]string{
			{"missing-fallback-1", "--acp"},
			{"fallback-bin", "--mode", "acp"},
		},
	}

	exe, args, err := ResolveCommand(profile)
	if err != nil {
		t.Fatalf("ResolveCommand failed: %v", err)
	}
	if exe != fallbackBin || !reflect.DeepEqual(args, []string{"--mode", "acp"}) {
		t.Fatalf("ResolveCommand = (%q, %v), want (%q, [--mode acp])", exe, args, fallbackBin)
	}
	if calls != 1 {
		t.Fatalf("ResolveCommand called searchDirs %d times, want 1", calls)
	}
}

func TestWindowsExecutableExtsAndLookInDirWindows(t *testing.T) {
	t.Run("default_and_custom_pathext_dedup_and_ps1_exclusion", func(t *testing.T) {
		got := windowsExecutableExts(".COM;.EXE;.BAT;.CMD;.PS1;.VBS; .JS ; py ; .PY ; . ; ; .ps1")
		want := []string{".exe", ".cmd", ".bat", ".com", ".vbs", ".js", ".py"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("windowsExecutableExts = %v, want %v", got, want)
		}
	})

	t.Run("empty_pathext_uses_defaults", func(t *testing.T) {
		got := windowsExecutableExts("")
		want := []string{".exe", ".cmd", ".bat", ".com"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("windowsExecutableExts(\"\") = %v, want %v", got, want)
		}
	})

	t.Run("lookInDirWindows_resolves_custom_pathext_and_rejects_ps1", func(t *testing.T) {
		dir := t.TempDir()
		writeFile := func(name string) string {
			p := filepath.Join(dir, name)
			if err := os.WriteFile(p, []byte("stub"), 0o644); err != nil {
				t.Fatalf("write %s: %v", name, err)
			}
			return p
		}

		ps1Only := writeFile("onlyps1.ps1")
		_ = ps1Only
		customPy := writeFile("mytool.py")
		_ = writeFile("mytool.ps1")
		bothCmd := writeFile("prefer.cmd")
		_ = writeFile("prefer.py")
		dottedExe := writeFile("agent.v2.exe")
		compoundExe := writeFile("foo.bat.exe")
		if err := os.MkdirAll(filepath.Join(dir, "dirtool.exe"), 0o755); err != nil {
			t.Fatalf("mkdir dirtool.exe: %v", err)
		}
		dirToolCmd := writeFile("dirtool.cmd")

		pathExt := ".COM;.EXE;.BAT;.CMD;.PS1;.Py"

		// Reject .ps1 even when listed in PATHEXT.
		if got, ok := lookInDirWindows(dir, "onlyps1", pathExt); ok || got != "" {
			t.Fatalf("expected onlyps1.ps1 to be rejected, got (%q, %v)", got, ok)
		}
		// Reject explicit .ps1 extension (case-insensitive).
		if got, ok := lookInDirWindows(dir, "onlyps1.PS1", pathExt); ok || got != "" {
			t.Fatalf("expected explicit .PS1 to be rejected, got (%q, %v)", got, ok)
		}
		// Resolve custom PATHEXT extension (.py, mixed case in PATHEXT) while skipping .ps1.
		if got, ok := lookInDirWindows(dir, "mytool", pathExt); !ok || got != customPy {
			t.Fatalf("lookInDirWindows(mytool) = (%q, %v), want (%q, true)", got, ok, customPy)
		}
		// Default extensions (.exe/.cmd/.bat/.com) take precedence over custom PATHEXT extensions.
		if got, ok := lookInDirWindows(dir, "prefer", pathExt); !ok || got != bothCmd {
			t.Fatalf("lookInDirWindows(prefer) = (%q, %v), want (%q, true)", got, ok, bothCmd)
		}
		// Explicit non-.ps1 extension resolves directly.
		if got, ok := lookInDirWindows(dir, "mytool.py", pathExt); !ok || got != customPy {
			t.Fatalf("lookInDirWindows(mytool.py) = (%q, %v), want (%q, true)", got, ok, customPy)
		}
		// Dotted names without an executable extension fall through to PATHEXT (matching lp_windows.go).
		if got, ok := lookInDirWindows(dir, "agent.v2", pathExt); !ok || got != dottedExe {
			t.Fatalf("lookInDirWindows(agent.v2) = (%q, %v), want (%q, true)", got, ok, dottedExe)
		}
		// Compound extensions like foo.bat.exe resolve when foo.bat itself is absent.
		if got, ok := lookInDirWindows(dir, "foo.bat", pathExt); !ok || got != compoundExe {
			t.Fatalf("lookInDirWindows(foo.bat) = (%q, %v), want (%q, true)", got, ok, compoundExe)
		}
		// Directories matching an executable extension are skipped in favor of real files.
		if got, ok := lookInDirWindows(dir, "dirtool", pathExt); !ok || got != dirToolCmd {
			t.Fatalf("lookInDirWindows(dirtool) = (%q, %v), want (%q, true)", got, ok, dirToolCmd)
		}
	})

	t.Run("windows_path_separators_and_lookpath_fallback", func(t *testing.T) {
		dir := t.TempDir()
		exeFile := filepath.Join(dir, "direct.exe")
		ps1File := filepath.Join(dir, "direct.PS1")
		if err := os.WriteFile(exeFile, []byte("stub"), 0o644); err != nil {
			t.Fatalf("write direct.exe: %v", err)
		}
		if err := os.WriteFile(ps1File, []byte("stub"), 0o644); err != nil {
			t.Fatalf("write direct.PS1: %v", err)
		}

		lookPathCalls := 0
		stubLookPath := func(name string) (string, error) {
			lookPathCalls++
			switch name {
			case "C:sysutil":
				return `C:\Windows\System32\sysutil.exe`, nil
			case "ps1-via-lookpath":
				return `C:\tools\ps1-via-lookpath.PS1`, nil
			default:
				return "", os.ErrNotExist
			}
		}

		// Path separator hits directly without calling LookPath.
		if got, ok := findExecutableInDirsForOS("windows", exeFile, []string{dir}, nil, stubLookPath); !ok || got != exeFile {
			t.Fatalf("windows slash path = (%q, %v), want (%q, true)", got, ok, exeFile)
		}
		if lookPathCalls != 0 {
			t.Fatalf("expected LookPath not to be called for direct slash path, got %d calls", lookPathCalls)
		}

		// Path separator pointing to .PS1 is rejected without calling LookPath.
		if got, ok := findExecutableInDirsForOS("windows", ps1File, []string{dir}, nil, stubLookPath); ok || got != "" {
			t.Fatalf("expected windows .PS1 slash path to be rejected, got (%q, %v)", got, ok)
		}
		if lookPathCalls != 0 {
			t.Fatalf("expected LookPath not to be called for .PS1 slash path, got %d calls", lookPathCalls)
		}

		// Precomputed dirs hit avoids LookPath fallback.
		if got, ok := findExecutableInDirsForOS("windows", "direct", []string{dir}, nil, stubLookPath); !ok || got != exeFile {
			t.Fatalf("windows precomputed dir hit = (%q, %v), want (%q, true)", got, ok, exeFile)
		}
		if lookPathCalls != 0 {
			t.Fatalf("expected LookPath not to be called when precomputed dirs hit, got %d calls", lookPathCalls)
		}

		// Drive-relative / system fallback resolves via LookPath on Windows.
		if got, ok := findExecutableInDirsForOS("windows", "C:sysutil", []string{dir}, nil, stubLookPath); !ok || got != `C:\Windows\System32\sysutil.exe` {
			t.Fatalf("windows LookPath fallback = (%q, %v), want (C:\\Windows\\System32\\sysutil.exe, true)", got, ok)
		}
		if lookPathCalls != 1 {
			t.Fatalf("expected 1 LookPath fallback call, got %d", lookPathCalls)
		}

		// LookPath fallback still rejects .ps1/.PS1 shims on Windows.
		if got, ok := findExecutableInDirsForOS("windows", "ps1-via-lookpath", []string{dir}, nil, stubLookPath); ok || got != "" {
			t.Fatalf("expected LookPath .PS1 fallback to be rejected, got (%q, %v)", got, ok)
		}

		// POSIX misses never invoke LookPath fallback.
		posixLookPathCalls := 0
		if got, ok := findExecutableInDirsForOS("linux", "missing-on-linux", []string{dir}, nil, func(string) (string, error) {
			posixLookPathCalls++
			return "/usr/bin/should-not-be-called", nil
		}); ok || got != "" {
			t.Fatalf("expected linux miss, got (%q, %v)", got, ok)
		}
		if posixLookPathCalls != 0 {
			t.Fatalf("expected LookPath not to be called on linux, got %d calls", posixLookPathCalls)
		}
	})

	t.Run("windows_precomputed_pathext_avoids_per_dir_recomputation", func(t *testing.T) {
		root := t.TempDir()
		dir1 := filepath.Join(root, "d1")
		dir2 := filepath.Join(root, "d2")
		dir3 := filepath.Join(root, "d3")
		for _, d := range []string{dir1, dir2, dir3} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}
		target := filepath.Join(dir3, "wincli.py")
		if err := os.WriteFile(target, []byte("stub"), 0o644); err != nil {
			t.Fatalf("write wincli.py: %v", err)
		}

		t.Setenv("PATHEXT", ".COM;.EXE;.BAT;.CMD;.PY")

		origExtsFn := windowsExecutableExtsFn
		t.Cleanup(func() { windowsExecutableExtsFn = origExtsFn })

		calls := 0
		windowsExecutableExtsFn = func(pathExt string) []string {
			calls++
			return origExtsFn(pathExt)
		}

		// Precomputing winExts once per pass avoids recomputing PATHEXT across multiple lookups and directories.
		winExts := windowsExecutableExtsForOS("windows")
		if calls != 1 {
			t.Fatalf("windowsExecutableExtsForOS called windowsExecutableExts %d times, want 1", calls)
		}
		dirs := []string{dir1, dir2, dir3}
		if got, ok := findExecutableInDirsForOS("windows", "missing-cmd", dirs, winExts, nil); ok || got != "" {
			t.Fatalf("expected missing-cmd to miss, got (%q, %v)", got, ok)
		}
		if got, ok := findExecutableInDirsForOS("windows", "wincli", dirs, winExts, nil); !ok || got != target {
			t.Fatalf("findExecutableInDirsForOS(wincli) = (%q, %v), want (%q, true)", got, ok, target)
		}
		if calls != 1 {
			t.Fatalf("expected precomputed winExts to avoid extra PATHEXT parses, got %d calls", calls)
		}

		// Even when winExts is nil, scanning multiple directories computes PATHEXT once per lookup.
		calls = 0
		if got, ok := findExecutableInDirsForOS("windows", "wincli", dirs, nil, nil); !ok || got != target {
			t.Fatalf("findExecutableInDirsForOS(wincli, nil) = (%q, %v), want (%q, true)", got, ok, target)
		}
		if calls != 1 {
			t.Fatalf("expected nil winExts to parse PATHEXT once across all dirs, got %d calls", calls)
		}

		// POSIX never parses PATHEXT.
		calls = 0
		if got := windowsExecutableExtsForOS("linux"); got != nil {
			t.Fatalf("expected nil winExts on linux, got %v", got)
		}
		if calls != 0 {
			t.Fatalf("expected 0 PATHEXT parses on linux, got %d", calls)
		}
	})
}

func BenchmarkDiscoverAgentsInDir(b *testing.B) {
	for _, pathCount := range []int{5, 15, 30} {
		b.Run(fmt.Sprintf("path_%d", pathCount), func(b *testing.B) {
			agentsDir := setupDiscoveryBenchmarkEnv(b, pathCount)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				agents, errs := DiscoverAgentsInDir(agentsDir, nil)
				if len(errs) != 0 || len(agents) == 0 {
					b.Fatalf("unexpected discovery result: agents=%d errs=%v", len(agents), errs)
				}
			}
		})
	}
}
