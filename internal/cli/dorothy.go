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

const helpText = `Tip: For text containing quotes, newlines, backslashes, or JSON on Windows, prefer --stdin, --json-stdin, or --file <path>.

dorothy - Dorothy Core CLI (localhost HTTP IPC)

Global Flags:
  --data-dir <dir>         Dorothy data directory (default: $DOROTHY_HOME or ~/.dorothy)
  --addr <url>             Override Core IPC address (default: $DOROTHY_ADDR or <data-dir>/ipc.json)
  --token <token>          Override Bearer token (default: $DOROTHY_TOKEN or <data-dir>/ipc.json)
  --workspace <ws-id>      Target workspace ID header (X-Dorothy-Workspace)
  --client-id <id>         Stable local client ID for idempotency/tracking (X-Dorothy-Client-ID)
  --request-id <id>        Idempotent request key paired with --client-id (X-Dorothy-Request-ID)
  --expected-version <n>   Optimistic lock version for updates (X-Dorothy-Expected-Version)
  -h, --help               Show this help message

Commands:
  dorothy serve
  dorothy status
  dorothy clients
  dorothy events [--after-seq N] [--limit N] [--branch <ref>] [--segment <id>] [--instance-id <id>]
  dorothy notifications list [--all]
  dorothy notifications ack --id <id>
  dorothy actions
  dorothy config list|describe|get|set|reset|history|rollback
  dorothy harness list|status|probe|use|policy get|policy set
  dorothy model list|use|policy set
  dorothy stop
  dorothy settings [list|describe|get|set|reset|history|rollback]
  dorothy message (--text <text> | --stdin | --file <path>)
  dorothy message withdraw --id <msg-id>
  dorothy workspace list
  dorothy workspace get --id <ws-id>
  dorothy workspace resolve --path <dir> [--name <name>] [--repo-hint <hint>]
  dorothy branch list
  dorothy task list [--workspace <ws-id>]
  dorothy task create --title <title> [--workspace <ws-id>] [--path <dir>] [--branch <ref>]
  dorothy task get --id <task-id>
  dorothy task update --id <task-id> [--expected-version <n>] [--title <t>] [--status <s>] [--note <n>] [--evidence <e>]
  dorothy task report --id <task-id> [--expected-version <n>] --note <n> [--evidence <e>]
  dorothy task complete --id <task-id> [--expected-version <n>]
  dorothy task cancel --id <task-id> [--expected-version <n>]
  dorothy agreement list [--all]
  dorothy agreement add --source-msg <id> (--text <text> | --stdin | --file <path> | --json-stdin)
  dorothy agreement remove --id <id>

  dorothy cognition list [--all]
  dorothy cognition history --id <id>
  dorothy cognition add (--text <text> | --stdin | --file <path> | --json-stdin) [--reason <r>] [--pinned]
  dorothy cognition update --id <id> (--text <text> | --stdin | --file <path> | --json-stdin) [--reason <r>]
  dorothy cognition remove --id <id>

  dorothy history recent [--limit N]
  dorothy history search <query> [--limit N]
  dorothy history get <msg-id>
  dorothy history read --segment <id>

  dorothy reminder list [--all]
  dorothy reminder add (--when <time> | --cron <expr>) [--tz <iana>] [--missed-policy coalesce|skip|catch_up] [--unless-reply <exact-text>] (--text <text> | --stdin | --file <path> | --json-stdin)
  dorothy reminder pause --id <id>
  dorothy reminder resume --id <id>
  dorothy reminder delete --id <id>
  dorothy reminder triggers [--reminder <id>] [--pending-view]
  dorothy reminder ack --id <trigger-id>

  dorothy browser navigate <url>
  dorothy browser snapshot
  dorothy browser click --target <target>
  dorothy browser type --target <target> (--text <text> | --stdin | --file <path>) [--submit]
  dorothy browser press-key --key <key>
  dorothy browser screenshot [--out <path>] [--full-page] [--scale css|device]
  dorothy browser back
  dorothy browser tabs
  dorothy browser eval (--script <js> | --stdin | --file <path>)
  dorothy browser close

  dorothy segment list
  dorothy segment tree
  dorothy segment read --segment <id>
  dorothy segment fork [--parent <id>] [--branch <ref>] [--role <branch|task>] [--brief <text>]
  dorothy segment message --segment <id> (--text <text> | --stdin | --file <path>) [--expected-version <v>]
  dorothy segment steer --segment <id> (--text <text> | --stdin | --file <path>) [--interrupt]
  dorothy segment takeover --segment <id> --expected-version <v> [--reason <r>]
  dorothy segment release --segment <id> --expected-version <v> [--note <n>]
  dorothy segment pause|resume|cancel --segment <id> [--expected-version <v>] [--reason <r>]
  dorothy segment seal --segment <id> [--summary <s>]
  dorothy segment merge --segment <id> [--target <ref>]
  dorothy segment rotate [--reason <r>] [--force]
  dorothy dream trigger

  dorothy batch (--file <path> | --json-stdin | --stdin) [--request-id <id>] [--continue-independent] [--dry-run]
  dorothy reflex run (--file <path> | --json-stdin | --stdin) [--request-id <id>] [--continue-independent] [--dry-run]
  dorothy reflex status --request-id <id>
  dorothy reflex list [--all]
  dorothy reflex show --id <rule-id>
  dorothy reflex save (--file <path> | --json-stdin | --stdin)
  dorothy reflex test-run --id <rule-id> [--grant <grant-id>] [--file <path> | --json-stdin]
  dorothy reflex enable --id <rule-id> [--grant <grant-id>]
  dorothy reflex update --id <rule-id> (--file <path> | --json-stdin | --stdin)
  dorothy reflex pause|resume|revoke --id <rule-id> [--reason <r>]
  dorothy reflex rollback --id <rule-id> --version <n> [--reason <r>]
  dorothy reflex runs [--rule <rule-id>]
  dorothy reflex candidate (list | add | test-run | promote) ...
  dorothy reflex grant (list | add | narrow | revoke) ...
  dorothy reflex emit (--file <path> | --json-stdin | --stdin)
  dorothy reflex watch-pr (--json-stdin | --file <path>)   create a draft read-only watch
  dorothy reflex show-pr|poll-pr --id <rule-id>
  dorothy reflex judgments [--rule <rule-id>]
  dorothy reflex resolve --id <judgment-id> --answer <text>
  dorothy task list [--workspace <ws>] [--status <s>] [--page <n>] [--page-size <n>]

  dorothy app list [--all]
  dorothy app register (--json-stdin | --file <path>)
  dorothy app import-plugin <local-dir> [--dry-run] [--yes] [--json] [--overwrite] [--rename <server>=<alias>[,...]]
  dorothy app probe <connection>
  dorothy app revoke <connection> <operation> [--reason <r>]
  dorothy app remove <connection>
  dorothy app <connection> <operation> [--object <ref>] [--revision <rev>] [--stdin | --json-stdin | --file <path>] [-- <args...>]

  dorothy view bind --execution <run-id> --step <step-id> --block <block-id> --fields <f1,f2,...> [--segment <seg-id>] [--turn <turn-id>] [--block-index <n>] [--window-days <n>] [--window-label <l>] [--time-field <f>] [--group-by <field>] [--unknown-label <l>] [--json-stdin | --file <path>]
  dorothy view refresh --id <def-id> [--request-id <req-id>] [--segment <seg-id>] [--generation <n>] [--attempt-epoch <n>] [--presentation-rev <n>]
`

type parsedFlags struct {
	bools       map[string]bool
	values      map[string]string
	set         map[string]bool
	positionals []string
}

func (p *parsedFlags) has(name string) bool {
	return p.set[name]
}

func (p *parsedFlags) boolVal(name string) bool {
	return p.bools[name]
}

func (p *parsedFlags) strVal(name string) string {
	return p.values[name]
}

type textSource struct {
	text       string
	jsonBytes  []byte
	fromJSON   bool
	fromInline bool
}

// Run executes the dorothy CLI with the provided arguments and streams, returning
// an OS exit code (0 on success, 1 on IPC/runtime error, 2 on usage error).
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if stdin == nil {
		stdin = strings.NewReader("")
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	var global ClientConfig
	rest, helpRequested, err := consumeLeadingGlobals(args, &global)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dorothy: %v\n", err)
		return 2
	}
	if helpRequested {
		_, _ = io.WriteString(stdout, helpText)
		return 0
	}
	if len(rest) == 0 {
		_, _ = io.WriteString(stderr, helpText)
		return 2
	}

	cmd := rest[0]
	if cmd == "help" {
		_, _ = io.WriteString(stdout, helpText)
		return 0
	}

	subArgs := rest[1:]
	if cmd != "status" {
		var subHelp bool
		subArgs, subHelp, err = consumeLeadingGlobals(subArgs, &global)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "dorothy: %v\n", err)
			return 2
		}
		if subHelp {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
	}

	code := dispatch(context.Background(), cmd, subArgs, global, stdin, stdout, stderr)
	return code
}

func consumeLeadingGlobals(args []string, global *ClientConfig) ([]string, bool, error) {
	i := 0
	for i < len(args) {
		arg := args[i]
		if arg == "--" {
			return args[i+1:], false, nil
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			return args[i:], false, nil
		}

		name, inlineVal, hasEq := splitFlagToken(arg)
		switch name {
		case "help", "h":
			if hasEq {
				v, err := strconv.ParseBool(inlineVal)
				if err != nil {
					return nil, false, fmt.Errorf("invalid boolean value for --%s: %q", name, inlineVal)
				}
				if v {
					return nil, true, nil
				}
			} else {
				return nil, true, nil
			}
			i++
		case "restricted":
			v := true
			if hasEq {
				parsed, err := strconv.ParseBool(inlineVal)
				if err != nil {
					return nil, false, fmt.Errorf("invalid boolean value for --%s: %q", name, inlineVal)
				}
				v = parsed
			}
			global.Restricted = v
			i++
		case "data-dir", "addr", "token", "as-caller", "as-segment", "workspace", "client-id", "request-id", "expected-version":
			val := inlineVal
			if !hasEq {
				if i+1 >= len(args) {
					return nil, false, fmt.Errorf("flag --%s requires a value", name)
				}
				i++
				val = args[i]
			}
			applyGlobalFlag(global, name, val)
			i++
		default:
			// Not a global flag; let the subcommand parser handle or reject it.
			return args[i:], false, nil
		}
	}
	return nil, false, nil
}

func applyGlobalFlag(global *ClientConfig, name, val string) {
	switch name {
	case "data-dir":
		global.DataDir = val
	case "addr":
		global.Addr = val
	case "token":
		global.Token = val
	case "as-caller":
		global.AsCaller = val
	case "as-segment":
		global.AsSegment = val
	case "workspace":
		global.Workspace = val
	case "client-id":
		global.ClientID = val
	case "request-id":
		global.RequestID = val
	case "expected-version":
		global.ExpectedVersion = val
	}
}

func splitFlagToken(arg string) (name string, val string, hasEq bool) {
	trimmed := strings.TrimPrefix(arg, "--")
	if trimmed == arg {
		trimmed = strings.TrimPrefix(arg, "-")
	}
	if idx := strings.IndexByte(trimmed, '='); idx >= 0 {
		return trimmed[:idx], trimmed[idx+1:], true
	}
	return trimmed, "", false
}

// parseFlags parses flags regardless of whether they appear before or after
// positional arguments, preventing Go's standard flag package stop-at-positional trap.
func parseFlags(args []string, boolFlags, valueFlags map[string]bool, global *ClientConfig) (*parsedFlags, bool, error) {
	pf := &parsedFlags{
		bools:  make(map[string]bool),
		values: make(map[string]string),
		set:    make(map[string]bool),
	}

	allBool := map[string]bool{"help": true, "h": true, "restricted": true}
	for k, v := range boolFlags {
		allBool[k] = v
	}
	allVal := map[string]bool{
		"data-dir": true, "addr": true, "token": true,
		"as-caller": true, "as-segment": true, "workspace": true,
		"client-id": true, "request-id": true, "expected-version": true,
	}
	for k, v := range valueFlags {
		allVal[k] = v
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			pf.positionals = append(pf.positionals, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			pf.positionals = append(pf.positionals, arg)
			continue
		}

		name, inlineVal, hasEq := splitFlagToken(arg)
		if allBool[name] {
			val := true
			if hasEq {
				parsed, err := strconv.ParseBool(inlineVal)
				if err != nil {
					return nil, false, fmt.Errorf("invalid boolean value for --%s: %q", name, inlineVal)
				}
				val = parsed
			}
			if name == "help" || name == "h" {
				if val {
					return pf, true, nil
				}
				continue
			}
			if name == "restricted" {
				global.Restricted = val
				continue
			}
			pf.bools[name] = val
			pf.set[name] = true
			continue
		}

		if allVal[name] {
			val := inlineVal
			if !hasEq {
				if i+1 >= len(args) {
					return nil, false, fmt.Errorf("flag --%s requires a value", name)
				}
				i++
				val = args[i]
			}
			if name == "data-dir" || name == "addr" || name == "token" ||
				name == "as-caller" || name == "as-segment" || name == "workspace" ||
				name == "client-id" || name == "request-id" || name == "expected-version" {
				applyGlobalFlag(global, name, val)
			} else {
				pf.values[name] = val
				pf.set[name] = true
			}
			continue
		}

		return nil, false, fmt.Errorf("unknown flag: %s", arg)
	}

	return pf, false, nil
}

func dispatch(ctx context.Context, cmd string, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	switch cmd {
	case "serve", "stop":
		return handleLocalCore(ctx, cmd, args, global, stdin, stdout, stderr)
	case "settings":
		return handleSettingsCmd(ctx, args, global, stdin, stdout, stderr)
	case "message":
		if len(args) > 0 && args[0] == "withdraw" {
			return handleMessageWithdraw(ctx, args[1:], global, stdout, stderr)
		}
		return handleLocalCore(ctx, cmd, args, global, stdin, stdout, stderr)
	case "status":
		return handleStatus(ctx, args, global, stdout, stderr)
	case "actions":
		return handleActions(ctx, args, global, stdout, stderr)
	case "config":
		return handleConfig(ctx, args, global, stdin, stdout, stderr)
	case "harness":
		return handleHarnessCmd(ctx, args, global, stdin, stdout, stderr)
	case "model":
		return handleModelCmd(ctx, args, global, stdin, stdout, stderr)
	case "agreement":
		return handleAgreement(ctx, args, global, stdin, stdout, stderr)
	case "cognition":
		return handleCognition(ctx, args, global, stdin, stdout, stderr)
	case "history":
		return handleHistory(ctx, args, global, stdout, stderr)
	case "reminder":
		return handleReminder(ctx, args, global, stdin, stdout, stderr)
	case "workspace":
		return handleWorkspace(ctx, args, global, stdout, stderr)
	case "task":
		return handleTask(ctx, args, global, stdout, stderr)
	case "branch":
		return handleBranch(ctx, args, global, stdout, stderr)
	case "events":
		return handleEvents(ctx, args, global, stdout, stderr)
	case "clients":
		return handleClients(ctx, args, global, stdout, stderr)
	case "notifications":
		return handleNotifications(ctx, args, global, stdout, stderr)
	case "browser":
		return handleBrowser(ctx, args, global, stdin, stdout, stderr)
	case "segment":
		return handleSegmentCmd(ctx, args, global, stdin, stdout, stderr)
	case "dream":
		return handleDream(ctx, args, global, stdout, stderr)
	case "batch":
		return handleBatch(ctx, args, global, stdin, stdout, stderr)
	case "reflex":
		return handleReflex(ctx, args, global, stdin, stdout, stderr)
	case "app":
		return handleApp(ctx, args, global, stdin, stdout, stderr)
	case "view":
		return handleViewCmd(ctx, args, global, stdin, stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "dorothy: unknown command %q (run `dorothy --help` for usage)\n", cmd)
		return 2
	}
}

func handleMessageWithdraw(ctx context.Context, args []string, global ClientConfig, stdout, stderr io.Writer) int {
	pf, help, err := parseFlags(args, nil, map[string]bool{"id": true}, &global)
	if err != nil {
		return usageErr(stderr, err)
	}
	if help {
		_, _ = io.WriteString(stdout, helpText)
		return 0
	}
	id, err := resolveIDArg(pf, "message withdraw")
	if err != nil {
		return usageErr(stderr, err)
	}
	return callAndPrint(ctx, global, http.MethodPost, "/v1/messages/"+url.PathEscape(id)+"/withdraw", nil, stdout, stderr)
}

func handleStatus(ctx context.Context, args []string, global ClientConfig, stdout, stderr io.Writer) int {
	pf, help, err := parseFlags(args, nil, nil, &global)
	if err != nil {
		return usageErr(stderr, err)
	}
	if help {
		_, _ = io.WriteString(stdout, helpText)
		return 0
	}
	if len(pf.positionals) > 0 {
		return usageErr(stderr, fmt.Errorf("unexpected arguments for status: %v", pf.positionals))
	}
	return callAndPrint(ctx, global, http.MethodGet, "/v1/status", nil, stdout, stderr)
}

func handleAgreement(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("agreement requires a subcommand: list, add, or remove"))
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "list":
		pf, help, err := parseFlags(rest, map[string]bool{"all": true}, nil, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for agreement list: %v", pf.positionals))
		}
		path := "/v1/agreements"
		if pf.boolVal("all") {
			path += "?all=true"
		}
		return callAndPrint(ctx, global, http.MethodGet, path, nil, stdout, stderr)

	case "add":
		pf, help, err := parseFlags(rest,
			map[string]bool{"stdin": true, "json-stdin": true},
			map[string]bool{"source-msg": true, "source-quote": true, "text": true, "file": true},
			&global,
		)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected positional arguments: %v", pf.positionals))
		}
		src, err := readTextSource(pf, "text", true, stdin)
		if err != nil {
			return usageErr(stderr, err)
		}

		var body model.AgreementAddRequest
		if src.fromJSON {
			if err := decodeJSONExact(src.jsonBytes, &body); err != nil {
				return usageErr(stderr, err)
			}
		} else {
			body.Text = src.text
		}
		if body.SourceMsgID == "" {
			body.SourceMsgID = strings.TrimSpace(pf.strVal("source-msg"))
		}
		if body.SourceQuote == "" && pf.has("source-quote") {
			body.SourceQuote = pf.strVal("source-quote")
		}
		if strings.TrimSpace(body.SourceMsgID) == "" {
			return usageErr(stderr, errors.New("agreement add requires --source-msg <id>"))
		}
		if strings.TrimSpace(body.Text) == "" {
			return usageErr(stderr, errors.New("agreement add requires non-empty text"))
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/agreements", body, stdout, stderr)

	case "remove":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"id": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, err := resolveIDArg(pf, "agreement remove")
		if err != nil {
			return usageErr(stderr, err)
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/agreements/"+url.PathEscape(id)+"/remove", nil, stdout, stderr)

	default:
		return usageErr(stderr, fmt.Errorf("unknown agreement subcommand %q", sub))
	}
}

func handleCognition(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("cognition requires a subcommand: list, history, add, update, or remove"))
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "list":
		pf, help, err := parseFlags(rest, map[string]bool{"all": true}, nil, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for cognition list: %v", pf.positionals))
		}
		path := "/v1/cognitions"
		if pf.boolVal("all") {
			path += "?all=true"
		}
		return callAndPrint(ctx, global, http.MethodGet, path, nil, stdout, stderr)

	case "history":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"id": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, err := resolveIDArg(pf, "cognition history")
		if err != nil {
			return usageErr(stderr, err)
		}
		return callAndPrint(ctx, global, http.MethodGet, "/v1/cognitions/"+url.PathEscape(id)+"/history", nil, stdout, stderr)

	case "add":
		pf, help, err := parseFlags(rest,
			map[string]bool{"stdin": true, "json-stdin": true, "pinned": true},
			map[string]bool{"text": true, "file": true, "reason": true},
			&global,
		)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected positional arguments: %v", pf.positionals))
		}
		src, err := readTextSource(pf, "text", true, stdin)
		if err != nil {
			return usageErr(stderr, err)
		}

		var body model.CognitionAddRequest
		if src.fromJSON {
			if err := decodeJSONExact(src.jsonBytes, &body); err != nil {
				return usageErr(stderr, err)
			}
		} else {
			body.Text = src.text
		}
		if body.Reason == "" && pf.has("reason") {
			body.Reason = pf.strVal("reason")
		}
		if pf.has("pinned") {
			body.Pinned = pf.boolVal("pinned")
		}
		if strings.TrimSpace(body.Source) == "" {
			body.Source = "cli"
		}
		if strings.TrimSpace(body.Text) == "" {
			return usageErr(stderr, errors.New("cognition add requires non-empty text"))
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/cognitions", body, stdout, stderr)

	case "update":
		pf, help, err := parseFlags(rest,
			map[string]bool{"stdin": true, "json-stdin": true, "pinned": true},
			map[string]bool{"id": true, "text": true, "file": true, "reason": true},
			&global,
		)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected positional arguments: %v", pf.positionals))
		}
		id := strings.TrimSpace(pf.strVal("id"))
		if id == "" {
			return usageErr(stderr, errors.New("cognition update requires --id <id>"))
		}
		src, err := readTextSource(pf, "text", true, stdin)
		if err != nil {
			return usageErr(stderr, err)
		}

		var body model.CognitionUpdateRequest
		if src.fromJSON {
			if err := decodeJSONExact(src.jsonBytes, &body); err != nil {
				return usageErr(stderr, err)
			}
		} else {
			body.Text = src.text
		}
		if body.Reason == "" && pf.has("reason") {
			body.Reason = pf.strVal("reason")
		}
		if pf.has("pinned") {
			p := pf.boolVal("pinned")
			body.Pinned = &p
		}
		if strings.TrimSpace(body.Source) == "" {
			body.Source = "cli"
		}
		if strings.TrimSpace(body.Text) == "" {
			return usageErr(stderr, errors.New("cognition update requires non-empty text"))
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/cognitions/"+url.PathEscape(id), body, stdout, stderr)

	case "remove":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"id": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, err := resolveIDArg(pf, "cognition remove")
		if err != nil {
			return usageErr(stderr, err)
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/cognitions/"+url.PathEscape(id)+"/remove", nil, stdout, stderr)

	default:
		return usageErr(stderr, fmt.Errorf("unknown cognition subcommand %q", sub))
	}
}

func handleHistory(ctx context.Context, args []string, global ClientConfig, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("history requires a subcommand: recent, search, or get"))
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "recent":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"limit": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for history recent: %v", pf.positionals))
		}
		path := "/v1/history/recent"
		if pf.has("limit") {
			limit, err := parsePositiveInt(pf.strVal("limit"), "limit")
			if err != nil {
				return usageErr(stderr, err)
			}
			path += "?limit=" + strconv.Itoa(limit)
		}
		return callAndPrint(ctx, global, http.MethodGet, path, nil, stdout, stderr)

	case "search":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"query": true, "limit": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		query := strings.TrimSpace(pf.strVal("query"))
		if query != "" && len(pf.positionals) > 0 {
			return usageErr(stderr, errors.New("specify either positional <query> or --query, not both"))
		}
		if query == "" && len(pf.positionals) > 0 {
			query = strings.TrimSpace(strings.Join(pf.positionals, " "))
		}
		if query == "" {
			return usageErr(stderr, errors.New("history search requires <query> or --query <q>"))
		}

		params := url.Values{}
		params.Set("q", query)
		if pf.has("limit") {
			limit, err := parsePositiveInt(pf.strVal("limit"), "limit")
			if err != nil {
				return usageErr(stderr, err)
			}
			params.Set("limit", strconv.Itoa(limit))
		}
		return callAndPrint(ctx, global, http.MethodGet, "/v1/history/search?"+params.Encode(), nil, stdout, stderr)

	case "get":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"id": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, err := resolveIDArg(pf, "history get")
		if err != nil {
			return usageErr(stderr, err)
		}
		return callAndPrint(ctx, global, http.MethodGet, "/v1/history/msg/"+url.PathEscape(id), nil, stdout, stderr)

	case "read":
		return handleHistoryReadSegment(ctx, rest, global, stdout, stderr)

	default:
		return usageErr(stderr, fmt.Errorf("unknown history subcommand %q", sub))
	}
}

func handleReminder(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("reminder requires a subcommand: list, add, pause, resume, delete, triggers, or ack"))
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "list":
		pf, help, err := parseFlags(rest, map[string]bool{"all": true}, nil, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for reminder list: %v", pf.positionals))
		}
		path := "/v1/reminders"
		if pf.boolVal("all") {
			path += "?all=true"
		}
		return callAndPrint(ctx, global, http.MethodGet, path, nil, stdout, stderr)

	case "add":
		pf, help, err := parseFlags(rest,
			map[string]bool{"stdin": true, "json-stdin": true},
			map[string]bool{"when": true, "cron": true, "text": true, "file": true, "tz": true, "timezone": true, "missed-policy": true, "unless-reply": true},
			&global,
		)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected positional arguments: %v", pf.positionals))
		}
		src, err := readTextSource(pf, "text", true, stdin)
		if err != nil {
			return usageErr(stderr, err)
		}

		var body model.ReminderAddRequest
		if src.fromJSON {
			if err := decodeJSONExact(src.jsonBytes, &body); err != nil {
				return usageErr(stderr, err)
			}
		} else {
			body.Text = src.text
		}
		if pf.has("unless-reply") {
			if body.UnlessReply != "" || strings.TrimSpace(pf.strVal("unless-reply")) == "" {
				return usageErr(stderr, errors.New("supply one non-empty --unless-reply"))
			}
			body.UnlessReply = pf.strVal("unless-reply")
		}
		if pf.has("when") && pf.has("cron") {
			return usageErr(stderr, errors.New("reminder add: --when and --cron are mutually exclusive"))
		}
		if body.When == "" && pf.has("when") {
			body.When = strings.TrimSpace(pf.strVal("when"))
		}
		if body.CronExpr == "" && pf.has("cron") {
			body.CronExpr = strings.TrimSpace(pf.strVal("cron"))
		}
		if body.Timezone == "" {
			if pf.has("tz") {
				body.Timezone = strings.TrimSpace(pf.strVal("tz"))
			} else if pf.has("timezone") {
				body.Timezone = strings.TrimSpace(pf.strVal("timezone"))
			}
		}
		if body.MissedPolicy == "" && pf.has("missed-policy") {
			body.MissedPolicy = model.ReminderMissedPolicy(strings.TrimSpace(pf.strVal("missed-policy")))
		}
		if strings.TrimSpace(body.When) == "" && body.FireAt == nil && strings.TrimSpace(body.CronExpr) == "" {
			return usageErr(stderr, errors.New("reminder add requires --when <time> or --cron <expr>"))
		}
		if strings.TrimSpace(body.Text) == "" {
			return usageErr(stderr, errors.New("reminder add requires non-empty text"))
		}
		if _, err := model.NormalizeReplyCondition(body.UnlessReply, body.CronExpr); err != nil {
			return usageErr(stderr, err)
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/reminders", body, stdout, stderr)

	case "pause", "resume", "delete":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"id": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, err := resolveIDArg(pf, "reminder "+sub)
		if err != nil {
			return usageErr(stderr, err)
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/reminders/"+url.PathEscape(id)+"/"+sub, nil, stdout, stderr)

	case "triggers":
		pf, help, err := parseFlags(rest, map[string]bool{"pending-view": true}, map[string]bool{"reminder": true, "id": true, "limit": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for reminder triggers: %v", pf.positionals))
		}
		params := url.Values{}
		remID := strings.TrimSpace(pf.strVal("reminder"))
		if remID == "" {
			remID = strings.TrimSpace(pf.strVal("id"))
		}
		if remID != "" {
			params.Set("reminder_id", remID)
		}
		if pf.boolVal("pending-view") {
			params.Set("pending_view", "true")
		}
		if pf.has("limit") {
			limit, err := parsePositiveInt(pf.strVal("limit"), "limit")
			if err != nil {
				return usageErr(stderr, err)
			}
			params.Set("limit", strconv.Itoa(limit))
		}
		path := "/v1/reminders/triggers"
		if encoded := params.Encode(); encoded != "" {
			path += "?" + encoded
		}
		return callAndPrint(ctx, global, http.MethodGet, path, nil, stdout, stderr)

	case "ack":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"id": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, err := resolveIDArg(pf, "reminder ack")
		if err != nil {
			return usageErr(stderr, err)
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/reminders/triggers/"+url.PathEscape(id)+"/ack", nil, stdout, stderr)

	default:
		return usageErr(stderr, fmt.Errorf("unknown reminder subcommand %q", sub))
	}
}

func handleBrowser(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("browser requires a subcommand: navigate, snapshot, click, type, press-key, screenshot, back, tabs, eval, or close"))
	}
	sub := args[0]
	rest := args[1:]

	var req model.BrowserActionRequest
	switch sub {
	case "navigate":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"url": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		targetURL := strings.TrimSpace(pf.strVal("url"))
		if targetURL != "" && len(pf.positionals) > 0 {
			return usageErr(stderr, errors.New("specify either positional <url> or --url, not both"))
		}
		if targetURL == "" {
			if len(pf.positionals) != 1 {
				return usageErr(stderr, errors.New("browser navigate requires <url> or --url <url>"))
			}
			targetURL = strings.TrimSpace(pf.positionals[0])
		}
		if targetURL == "" {
			return usageErr(stderr, errors.New("browser navigate requires non-empty url"))
		}
		req = model.BrowserActionRequest{Action: "navigate", URL: targetURL}

	case "snapshot":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"target": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for browser snapshot: %v", pf.positionals))
		}
		req = model.BrowserActionRequest{Action: "snapshot", Target: strings.TrimSpace(pf.strVal("target"))}

	case "click":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"target": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for browser click: %v", pf.positionals))
		}
		target := strings.TrimSpace(pf.strVal("target"))
		if target == "" {
			return usageErr(stderr, errors.New("browser click requires --target <target>"))
		}
		req = model.BrowserActionRequest{Action: "click", Target: target}

	case "type":
		pf, help, err := parseFlags(rest,
			map[string]bool{"stdin": true, "json-stdin": true, "submit": true},
			map[string]bool{"target": true, "text": true, "file": true},
			&global,
		)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected positional arguments: %v", pf.positionals))
		}
		src, err := readTextSource(pf, "text", true, stdin)
		if err != nil {
			return usageErr(stderr, err)
		}
		if src.fromJSON {
			if err := decodeJSONExact(src.jsonBytes, &req); err != nil {
				return usageErr(stderr, err)
			}
			req.Action = "type"
			if req.Target == "" {
				req.Target = strings.TrimSpace(pf.strVal("target"))
			}
			if pf.has("submit") {
				req.Submit = pf.boolVal("submit")
			}
		} else {
			req = model.BrowserActionRequest{
				Action: "type",
				Target: strings.TrimSpace(pf.strVal("target")),
				Text:   src.text,
				Submit: pf.boolVal("submit"),
			}
		}
		if strings.TrimSpace(req.Target) == "" {
			return usageErr(stderr, errors.New("browser type requires --target <target>"))
		}

	case "press-key", "press_key":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"key": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for browser press-key: %v", pf.positionals))
		}
		key := strings.TrimSpace(pf.strVal("key"))
		if key == "" {
			return usageErr(stderr, errors.New("browser press-key requires --key <key>"))
		}
		req = model.BrowserActionRequest{Action: "press_key", Key: key}

	case "screenshot":
		pf, help, err := parseFlags(rest,
			map[string]bool{"full-page": true},
			map[string]bool{"out": true, "scale": true},
			&global,
		)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for browser screenshot: %v", pf.positionals))
		}
		scale := strings.TrimSpace(pf.strVal("scale"))
		if scale != "" && scale != "css" && scale != "device" {
			return usageErr(stderr, fmt.Errorf("invalid --scale %q: must be css or device", scale))
		}
		outPath := strings.TrimSpace(pf.strVal("out"))
		if outPath != "" {
			outPath = filepath.Clean(outPath)
		}
		req = model.BrowserActionRequest{
			Action:   "screenshot",
			OutPath:  outPath,
			FullPage: pf.boolVal("full-page"),
			Scale:    scale,
		}

	case "back":
		pf, help, err := parseFlags(rest, nil, nil, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for browser back: %v", pf.positionals))
		}
		req = model.BrowserActionRequest{Action: "back"}

	case "tabs":
		pf, help, err := parseFlags(rest, nil, nil, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for browser tabs: %v", pf.positionals))
		}
		req = model.BrowserActionRequest{Action: "tabs"}

	case "eval":
		pf, help, err := parseFlags(rest,
			map[string]bool{"stdin": true, "json-stdin": true},
			map[string]bool{"script": true, "file": true},
			&global,
		)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected positional arguments: %v", pf.positionals))
		}
		src, err := readTextSource(pf, "script", true, stdin)
		if err != nil {
			return usageErr(stderr, err)
		}
		if src.fromJSON {
			if err := decodeJSONExact(src.jsonBytes, &req); err != nil {
				return usageErr(stderr, err)
			}
			req.Action = "eval"
		} else {
			req = model.BrowserActionRequest{Action: "eval", Script: src.text}
		}
		if strings.TrimSpace(req.Script) == "" {
			return usageErr(stderr, errors.New("browser eval requires non-empty script"))
		}

	case "close":
		pf, help, err := parseFlags(rest, nil, nil, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for browser close: %v", pf.positionals))
		}
		req = model.BrowserActionRequest{Action: "close"}

	default:
		return usageErr(stderr, fmt.Errorf("unknown browser subcommand %q", sub))
	}

	return callAndPrint(ctx, global, http.MethodPost, "/v1/browser/action", req, stdout, stderr)
}

func handleDream(ctx context.Context, args []string, global ClientConfig, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("dream requires a subcommand: trigger"))
	}
	sub := args[0]
	rest := args[1:]
	if sub != "trigger" {
		return usageErr(stderr, fmt.Errorf("unknown dream subcommand %q", sub))
	}

	pf, help, err := parseFlags(rest, nil, nil, &global)
	if err != nil {
		return usageErr(stderr, err)
	}
	if help {
		_, _ = io.WriteString(stdout, helpText)
		return 0
	}
	if len(pf.positionals) > 0 {
		return usageErr(stderr, fmt.Errorf("unexpected arguments for dream trigger: %v", pf.positionals))
	}
	return callAndPrint(ctx, global, http.MethodPost, "/v1/dream/trigger", nil, stdout, stderr)
}

func readTextSource(pf *parsedFlags, inlineFlag string, allowJSON bool, stdin io.Reader) (textSource, error) {
	count := 0
	if pf.has(inlineFlag) {
		count++
	}
	if pf.boolVal("stdin") {
		count++
	}
	if pf.has("file") {
		count++
	}
	if allowJSON && pf.boolVal("json-stdin") {
		count++
	}

	if count == 0 {
		if allowJSON {
			return textSource{}, fmt.Errorf("one of --%s, --stdin, --file, or --json-stdin is required", inlineFlag)
		}
		return textSource{}, fmt.Errorf("one of --%s, --stdin, or --file is required", inlineFlag)
	}
	if count > 1 {
		if allowJSON {
			return textSource{}, fmt.Errorf("specify only one of --%s, --stdin, --file, or --json-stdin", inlineFlag)
		}
		return textSource{}, fmt.Errorf("specify only one of --%s, --stdin, or --file", inlineFlag)
	}

	if pf.has(inlineFlag) {
		return textSource{text: pf.strVal(inlineFlag), fromInline: true}, nil
	}
	if pf.boolVal("stdin") {
		raw, err := io.ReadAll(stdin)
		if err != nil {
			return textSource{}, fmt.Errorf("read stdin: %w", err)
		}
		raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
		return textSource{text: strings.TrimRight(string(raw), "\r\n")}, nil
	}
	if pf.has("file") {
		path := filepath.Clean(pf.strVal("file"))
		raw, err := os.ReadFile(path)
		if err != nil {
			return textSource{}, fmt.Errorf("read file %q: %w", path, err)
		}
		raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
		return textSource{text: strings.TrimRight(string(raw), "\r\n")}, nil
	}

	raw, err := io.ReadAll(stdin)
	if err != nil {
		return textSource{}, fmt.Errorf("read json stdin: %w", err)
	}
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	return textSource{jsonBytes: raw, fromJSON: true}, nil
}

func decodeJSONExact(raw []byte, dst any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return errors.New("--json-stdin received empty input")
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("invalid JSON on --json-stdin: %w", err)
	}
	return nil
}

func resolveIDArg(pf *parsedFlags, cmdName string) (string, error) {
	id := strings.TrimSpace(pf.strVal("id"))
	if id != "" && len(pf.positionals) > 0 {
		return "", fmt.Errorf("%s: specify either --id or positional <id>, not both", cmdName)
	}
	if id == "" {
		if len(pf.positionals) != 1 {
			return "", fmt.Errorf("%s requires --id <id>", cmdName)
		}
		id = strings.TrimSpace(pf.positionals[0])
	}
	if id == "" {
		return "", fmt.Errorf("%s requires non-empty id", cmdName)
	}
	return id, nil
}

func parsePositiveInt(raw, name string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("--%s must be a positive integer, got %q", name, raw)
	}
	return n, nil
}

func callAndPrint(ctx context.Context, global ClientConfig, method, path string, reqBody any, stdout, stderr io.Writer) int {
	client, err := DiscoverIPCClient(global)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dorothy: %v\n", err)
		return 1
	}
	raw, err := client.DoRaw(ctx, method, path, reqBody)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dorothy: %v\n", err)
		return 1
	}
	if err := writeFormattedJSON(stdout, raw); err != nil {
		_, _ = fmt.Fprintf(stderr, "dorothy: write output: %v\n", err)
		return 1
	}
	return 0
}

func writeFormattedJSON(w io.Writer, raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		_, err := io.WriteString(w, "{}\n")
		return err
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, trimmed, "", "  "); err != nil {
		// Fall back to writing raw payload if the server sent non-JSON 2xx content.
		_, wErr := w.Write(append(trimmed, '\n'))
		return wErr
	}
	buf.WriteByte('\n')
	_, err := w.Write(buf.Bytes())
	return err
}

func usageErr(stderr io.Writer, err error) int {
	_, _ = fmt.Fprintf(stderr, "dorothy: %v\n", err)
	return 2
}
