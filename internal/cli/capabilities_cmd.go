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
	"path/filepath"
	"strconv"
	"strings"

	"dorothy/internal/model"
)

const appHelpText = `doro app - Explicitly managed external CLI & standard MCP capabilities

Usage:
  doro app list [--all] [--search <text> [--offset <n>]]
  doro app register (--json-stdin | --file <path>)
  doro app import-plugin <local-dir> [--dry-run] [--yes] [--json] [--overwrite] [--rename <server>=<alias>[,...]]
  doro app remove <connection>
  doro app probe <connection>
  doro app revoke <connection> <operation> [--reason <r>]
  doro app refresh <connection> <operation> [--object <ref>] [--revision <rev>] [--view <id>] [--timeout <ms>] [-- <args...>]
  doro app watch add (--json-stdin | --file <path>)
  doro app watch list [--connection <name>]
  doro app event (--json-stdin | --file <path>)
  doro app <connection> <operation> [--object <ref>] [--revision <rev>] [--timeout <ms>] [--stdin | --json-stdin | --file <path>] [-- <args...>]

Reserved shell/observation verbs (cannot be shadowed by external connections):
  list, open, close, focus, snapshot, screenshot
`

func handleApp(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("app requires a subcommand or `<connection> <operation>` (run `doro app --help`)"))
	}

	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]

	switch sub {
	case "-h", "--help", "help":
		_, _ = io.WriteString(stdout, appHelpText)
		return 0

	case "list":
		pf, help, err := parseFlags(rest, map[string]bool{"all": true}, map[string]bool{"search": true, "offset": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, appHelpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for app list: %v", pf.positionals))
		}
		path := "/v1/apps"
		q := url.Values{}
		if pf.boolVal("all") {
			q.Set("all", "true")
		}
		if pf.has("search") {
			term := strings.TrimSpace(pf.strVal("search"))
			if term == "" {
				return usageErr(stderr, errors.New("--search requires non-empty text"))
			}
			q.Set("search", term)
		}
		if pf.has("offset") {
			n, err := strconv.Atoi(pf.strVal("offset"))
			if err != nil || n < 0 || !pf.has("search") {
				return usageErr(stderr, errors.New("--offset requires --search and a non-negative integer"))
			}
			q.Set("offset", strconv.Itoa(n))
		}
		if len(q) > 0 {
			path += "?" + q.Encode()
		}
		return callAndPrint(ctx, global, http.MethodGet, path, nil, stdout, stderr)

	case "register":
		return handleAppJSONPost(ctx, rest, global, stdin, stdout, stderr, "/v1/apps/register", "app register", &model.CapabilityConnectionConfig{})

	case "import-plugin":
		return handleAppImportPlugin(ctx, rest, global, stdin, stdout, stderr)

	case "remove":
		pf, help, err := parseFlags(rest, nil, nil, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, appHelpText)
			return 0
		}
		if len(pf.positionals) != 1 || strings.TrimSpace(pf.positionals[0]) == "" {
			return usageErr(stderr, errors.New("app remove requires <connection>"))
		}
		conn := url.PathEscape(strings.TrimSpace(pf.positionals[0]))
		return callAndPrint(ctx, global, http.MethodPost, "/v1/apps/"+conn+"/remove", nil, stdout, stderr)

	case "probe", "health":
		pf, help, err := parseFlags(rest, nil, nil, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, appHelpText)
			return 0
		}
		if len(pf.positionals) != 1 || strings.TrimSpace(pf.positionals[0]) == "" {
			return usageErr(stderr, errors.New("app probe requires <connection>"))
		}
		conn := url.PathEscape(strings.TrimSpace(pf.positionals[0]))
		return callAndPrint(ctx, global, http.MethodPost, "/v1/apps/"+conn+"/probe", nil, stdout, stderr)

	case "revoke":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"reason": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, appHelpText)
			return 0
		}
		if len(pf.positionals) != 2 {
			return usageErr(stderr, errors.New("app revoke requires <connection> <operation>"))
		}
		conn := url.PathEscape(strings.TrimSpace(pf.positionals[0]))
		op := url.PathEscape(strings.TrimSpace(pf.positionals[1]))
		body := model.CapabilityRevokeRequest{Reason: pf.strVal("reason")}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/apps/"+conn+"/ops/"+op+"/revoke", body, stdout, stderr)

	case "refresh":
		if len(rest) < 2 {
			return usageErr(stderr, errors.New("app refresh requires <connection> <operation>"))
		}
		return handleAppInvokeOrRefresh(ctx, rest[0], rest[1], rest[2:], true, global, stdin, stdout, stderr)

	case "watch", "watches":
		return handleAppWatch(ctx, rest, global, stdin, stdout, stderr)

	case "event":
		return handleAppJSONPost(ctx, rest, global, stdin, stdout, stderr, "/v1/apps/events", "app event", &model.CapabilityExternalEvent{})

	case "open", "close", "focus", "snapshot", "screenshot":
		// Reserved desktop WebView shell/observation verbs (operations.md §2, V2-02, V2-04).
		fmt.Fprintf(stderr, "doro: webview_unavailable: `doro app %s` is a reserved desktop WebView shell command and requires an active desktop WebView host\n", sub)
		return 1

	default:
		if len(rest) == 0 {
			return usageErr(stderr, fmt.Errorf("app %q requires an operation name (usage: doro app <connection> <operation>)", args[0]))
		}
		return handleAppInvokeOrRefresh(ctx, args[0], rest[0], rest[1:], false, global, stdin, stdout, stderr)
	}
}

func handleAppWatch(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("app watch requires a subcommand: add or list"))
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "add":
		return handleAppJSONPost(ctx, rest, global, stdin, stdout, stderr, "/v1/apps/watches", "app watch add", &model.CapabilityWaitSpec{})
	case "list":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"connection": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, appHelpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for app watch list: %v", pf.positionals))
		}
		path := "/v1/apps/watches"
		if conn := strings.TrimSpace(pf.strVal("connection")); conn != "" {
			path += "?connection=" + url.QueryEscape(conn)
		}
		return callAndPrint(ctx, global, http.MethodGet, path, nil, stdout, stderr)
	default:
		return usageErr(stderr, fmt.Errorf("unknown app watch subcommand %q (expected add or list)", sub))
	}
}

func handleAppJSONPost(
	ctx context.Context,
	args []string,
	global ClientConfig,
	stdin io.Reader,
	stdout, stderr io.Writer,
	path string,
	cmdLabel string,
	dst any,
) int {
	pf, help, err := parseFlags(args, map[string]bool{"json-stdin": true}, map[string]bool{"file": true}, &global)
	if err != nil {
		return usageErr(stderr, err)
	}
	if help {
		_, _ = io.WriteString(stdout, appHelpText)
		return 0
	}
	if len(pf.positionals) > 0 {
		return usageErr(stderr, fmt.Errorf("unexpected positional arguments for %s: %v", cmdLabel, pf.positionals))
	}
	raw, err := readJSONFlagSource(pf, stdin, cmdLabel)
	if err != nil {
		return usageErr(stderr, err)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return usageErr(stderr, fmt.Errorf("%s invalid JSON: %w", cmdLabel, err))
	}
	return callAndPrint(ctx, global, http.MethodPost, path, dst, stdout, stderr)
}

func handleAppInvokeOrRefresh(
	ctx context.Context,
	conn string,
	op string,
	rest []string,
	isRefresh bool,
	global ClientConfig,
	stdin io.Reader,
	stdout, stderr io.Writer,
) int {
	// Parse doro flags before `--`; everything after `--` is passed verbatim to the target tool
	// without splitting spaces or quotes (V2-04).
	pf, help, err := parseFlags(
		rest,
		map[string]bool{"stdin": true, "json-stdin": true},
		map[string]bool{"object": true, "revision": true, "view": true, "timeout": true, "file": true},
		&global,
	)
	if err != nil {
		return usageErr(stderr, err)
	}
	if help {
		_, _ = io.WriteString(stdout, appHelpText)
		return 0
	}

	req := model.CapabilityInvokeRequest{
		Connection:       strings.TrimSpace(conn),
		Operation:        strings.TrimSpace(op),
		Args:             pf.positionals,
		ObjectRef:        strings.TrimSpace(pf.strVal("object")),
		ExpectedRevision: strings.TrimSpace(pf.strVal("revision")),
		ViewID:           strings.TrimSpace(pf.strVal("view")),
	}
	if pf.has("timeout") {
		ms, pErr := strconv.Atoi(strings.TrimSpace(pf.strVal("timeout")))
		if pErr != nil || ms <= 0 {
			return usageErr(stderr, fmt.Errorf("--timeout must be a positive integer (milliseconds), got %q", pf.strVal("timeout")))
		}
		req.TimeoutMS = ms
	}

	sourceCount := 0
	if pf.boolVal("stdin") {
		sourceCount++
	}
	if pf.boolVal("json-stdin") {
		sourceCount++
	}
	if pf.has("file") {
		sourceCount++
	}
	if sourceCount > 1 {
		return usageErr(stderr, errors.New("specify at most one of --stdin, --json-stdin, or --file"))
	}

	if pf.boolVal("stdin") {
		raw, rErr := io.ReadAll(stdin)
		if rErr != nil {
			return usageErr(stderr, fmt.Errorf("read stdin: %w", rErr))
		}
		req.Stdin = string(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}))
	} else if pf.boolVal("json-stdin") {
		raw, rErr := io.ReadAll(stdin)
		if rErr != nil {
			return usageErr(stderr, fmt.Errorf("read json stdin: %w", rErr))
		}
		raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
		var inputMap map[string]any
		if err := decodeJSONExact(raw, &inputMap); err != nil {
			return usageErr(stderr, err)
		}
		req.Input = inputMap
	} else if pf.has("file") {
		filePath := filepath.Clean(pf.strVal("file"))
		raw, rErr := os.ReadFile(filePath)
		if rErr != nil {
			return usageErr(stderr, fmt.Errorf("read file %q: %w", filePath, rErr))
		}
		raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
		// If the file contains a JSON object, populate Input so MCP tools can consume structured JSON directly;
		// always keep FilePath / Stdin available for CLI tools as well.
		var inputMap map[string]any
		if json.Unmarshal(raw, &inputMap) == nil && inputMap != nil {
			req.Input = inputMap
		} else {
			req.Stdin = string(raw)
		}
	}

	verb := "invoke"
	if isRefresh {
		verb = "refresh"
	}
	path := "/v1/apps/" + url.PathEscape(req.Connection) + "/ops/" + url.PathEscape(req.Operation) + "/" + verb
	return callAndPrint(ctx, global, http.MethodPost, path, req, stdout, stderr)
}

func readJSONFlagSource(pf *parsedFlags, stdin io.Reader, cmdLabel string) ([]byte, error) {
	hasStdin := pf.boolVal("json-stdin")
	hasFile := pf.has("file")
	if !hasStdin && !hasFile {
		return nil, fmt.Errorf("%s requires --json-stdin or --file <path>", cmdLabel)
	}
	if hasStdin && hasFile {
		return nil, fmt.Errorf("%s: specify either --json-stdin or --file, not both", cmdLabel)
	}
	var raw []byte
	var err error
	if hasStdin {
		raw, err = io.ReadAll(stdin)
		if err != nil {
			return nil, fmt.Errorf("read json stdin: %w", err)
		}
	} else {
		path := filepath.Clean(pf.strVal("file"))
		raw, err = os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read file %q: %w", path, err)
		}
	}
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("%s received empty JSON input", cmdLabel)
	}
	return raw, nil
}
