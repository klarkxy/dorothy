package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"dorothy/internal/core"
	"dorothy/internal/model"
)

func handleLocalCore(ctx context.Context, cmd string, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	var boolFlags, valueFlags map[string]bool
	if cmd == "message" {
		boolFlags = map[string]bool{"stdin": true}
		valueFlags = map[string]bool{"text": true, "file": true}
	}
	flags, help, err := parseFlags(args, boolFlags, valueFlags, &global)
	if err != nil {
		return usageErr(stderr, err)
	}
	if help {
		_, _ = io.WriteString(stdout, helpText)
		return 0
	}
	if len(flags.positionals) != 0 {
		return usageErr(stderr, errors.New("unexpected positional arguments"))
	}
	// Never let an invocation already carrying Agent IPC credentials fall
	// back to the owner's discovery credential.
	if global.Addr != "" || global.Token != "" || os.Getenv("DORO_ADDR") != "" || os.Getenv("DORO_TOKEN") != "" {
		return usageErr(stderr, errors.New("this command is for the local owner; use a terminal without IPC address/token overrides"))
	}
	dataDir := resolveDataDir(global.DataDir)
	if cmd == "serve" {
		return serveLocal(ctx, dataDir, stderr)
	}

	client, err := discoverLocalOwner(dataDir)
	if err != nil {
		fmt.Fprintf(stderr, "doro: %v\n", err)
		return 1
	}

	var method, path string
	var body any
	switch cmd {
	case "stop":
		method, path = http.MethodPost, "/v1/local/stop"
	case "settings":
		method, path = http.MethodGet, "/v1/local/settings"
	case "message":
		src, err := readTextSource(flags, "text", false, stdin)
		if err != nil {
			return usageErr(stderr, err)
		}
		method, path = http.MethodPost, "/v1/local/messages"
		body = map[string]string{"text": src.text}
	}
	raw, err := client.DoRaw(ctx, method, path, body)
	if err == nil {
		err = writeFormattedJSON(stdout, raw)
	}
	if err != nil {
		fmt.Fprintf(stderr, "doro: %v\n", err)
		return 1
	}
	return 0
}

func serveLocal(ctx context.Context, dir string, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	binDir := ""
	if exe, err := os.Executable(); err == nil {
		binDir = filepath.Dir(exe)
	}
	engine, _, err := core.StartLocal(ctx, core.LocalOptions{DataDir: dir, DoroBinDir: binDir, Standalone: true})
	if err != nil {
		fmt.Fprintf(stderr, "doro: start Core: %v\n", err)
		return 1
	}
	<-engine.Done()
	if err := engine.Close(); err != nil {
		fmt.Fprintf(stderr, "doro: stop Core: %v\n", err)
		return 1
	}
	return 0
}

func discoverLocalOwner(dir string) (*IPCClient, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "ipc.json"))
	if err != nil {
		return nil, fmt.Errorf("cannot read local Core discovery (start with doro serve): %w", err)
	}
	var info model.LocalIPCInfo
	if err := json.Unmarshal(bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf}), &info); err != nil {
		return nil, fmt.Errorf("invalid local Core discovery: %w", err)
	}
	if strings.TrimSpace(info.OwnerToken) == "" {
		return nil, errors.New("running Core does not provide an owner credential")
	}
	u, err := url.Parse(info.Addr)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid local Core address")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return NewIPCClient(info.Addr, info.OwnerToken, &http.Client{
		Timeout:       5 * time.Second,
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}), nil
}
