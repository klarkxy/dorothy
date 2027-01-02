package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
	if global.Addr != "" || global.Token != "" || os.Getenv("DOROTHY_ADDR") != "" || os.Getenv("DOROTHY_TOKEN") != "" {
		return usageErr(stderr, errors.New("this command is for the local owner; use a terminal without IPC address/token overrides"))
	}
	dataDir := resolveDataDir(global.DataDir)
	if cmd == "serve" {
		return serveLocal(ctx, dataDir, stdout, stderr)
	}

	client, err := discoverLocalOwner(dataDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dorothy: %v\n", err)
		return 1
	}
	attachCallerHeaders(client, global)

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
		_, _ = fmt.Fprintf(stderr, "dorothy: %v\n", err)
		return 1
	}
	return 0
}

func serveLocal(ctx context.Context, dir string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		_, _ = fmt.Fprintf(stderr, "dorothy: generate owner credential: %v\n", err)
		return 1
	}
	token := hex.EncodeToString(random[:])
	engine, _, err := core.StartLocal(ctx, core.LocalOptions{
		DataDir: dir, Standalone: true, OwnerToken: token,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dorothy: start Core: %v\n", err)
		return 1
	}
	// The capability is scoped to this listener. Keep it out of the
	// discovery file and all managed subprocess environments.
	endpoint, err := url.Parse(engine.IPCInfo().Addr)
	if err != nil || endpoint.Port() == "" {
		_ = engine.Close()
		_, _ = fmt.Fprintln(stderr, "dorothy: invalid owner listener address")
		return 1
	}
	if _, err := fmt.Fprintf(stdout, "%s=%s.%s\n", model.LocalOwnerTokenEnv, endpoint.Port(), token); err != nil {
		_ = engine.Close()
		_, _ = fmt.Fprintf(stderr, "dorothy: show owner credential: %v\n", err)
		return 1
	}
	<-engine.Done()
	if err := engine.Close(); err != nil {
		_, _ = fmt.Fprintf(stderr, "dorothy: stop Core: %v\n", err)
		return 1
	}
	return 0
}

func discoverLocalOwner(dir string) (*IPCClient, error) {
	port, token, valid := strings.Cut(strings.TrimSpace(os.Getenv(model.LocalOwnerTokenEnv)), ".")
	if !valid || port == "" || len(token) != 64 {
		return nil, errors.New("set DOROTHY_OWNER_TOKEN from the current dorothy serve terminal")
	}
	info, err := readIPCInfo(filepath.Join(dir, "ipc.json"))
	if err != nil {
		return nil, fmt.Errorf("cannot read local Core discovery (start with dorothy serve): %w", err)
	}
	u, err := url.Parse(info.Addr)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() != port || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid local Core address")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return NewIPCClient(info.Addr, token, &http.Client{
		Timeout:       5 * time.Second,
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}), nil
}
