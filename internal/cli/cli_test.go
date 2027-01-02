package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dorothy/internal/model"
)

type recordedReq struct {
	Method     string
	Path       string
	EscapedURI string
	Query      string
	Auth       string
	Body       []byte
}

func runCLI(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Run(args, strings.NewReader(stdin), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func startTestIPCServer(t *testing.T, wantToken string, handler func(w http.ResponseWriter, r *http.Request, rec recordedReq)) (*httptest.Server, *[]recordedReq) {
	t.Helper()
	var recorded []recordedReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		rec := recordedReq{
			Method:     r.Method,
			Path:       r.URL.Path,
			EscapedURI: r.RequestURI,
			Query:      r.URL.RawQuery,
			Auth:       r.Header.Get("Authorization"),
			Body:       body,
		}
		recorded = append(recorded, rec)

		if wantToken != "" && rec.Auth != "Bearer "+wantToken {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(model.IPCError{
				Code:  "unauthorized",
				Error: "missing or invalid bearer token",
			})
			return
		}
		handler(w, r, rec)
	}))
	t.Cleanup(srv.Close)
	return srv, &recorded
}

func writeIPCJSON(t *testing.T, dir string, info model.IPCInfo) {
	t.Helper()
	raw, err := json.Marshal(info)
	if err != nil {
		t.Fatalf("marshal ipc.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ipc.json"), raw, 0o600); err != nil {
		t.Fatalf("write ipc.json: %v", err)
	}
}

func TestHelpAndWindowsQuotingTip(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"-h"}, {"help"}, {"agreement", "--help"}} {
		code, out, errOut := runCLI(t, "", args...)
		if code != 0 {
			t.Fatalf("args %v exit=%d stderr=%q", args, code, errOut)
		}
		const wantTip = "Tip: For text containing quotes, newlines, backslashes, or JSON on Windows, prefer --stdin, --json-stdin, or --file <path>."
		if !strings.HasPrefix(out, wantTip) {
			t.Fatalf("args %v help missing required top tip:\ngot: %q", args, out)
		}
		if !strings.Contains(out, "dorothy browser screenshot") || !strings.Contains(out, "dorothy agreement add") {
			t.Fatalf("args %v help missing command tree:\n%s", args, out)
		}
	}
}

func TestDiscoveryOrderAndBearerAuth(t *testing.T) {
	// 1. Flag override beats env and ipc.json.
	flagSrv, flagReqs := startTestIPCServer(t, "flag-tok", func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		_ = json.NewEncoder(w).Encode(model.StatusResponse{ActiveAgreements: 3})
	})
	envSrv, envReqs := startTestIPCServer(t, "env-tok", func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		_ = json.NewEncoder(w).Encode(model.StatusResponse{ActiveAgreements: 2})
	})
	fileSrv, fileReqs := startTestIPCServer(t, "file-tok", func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		_ = json.NewEncoder(w).Encode(model.StatusResponse{ActiveAgreements: 1})
	})

	dataDir := t.TempDir()
	writeIPCJSON(t, dataDir, model.IPCInfo{
		Addr:      strings.TrimPrefix(fileSrv.URL, "http://"), // test host:port without scheme
		Token:     "file-tok",
		PID:       999,
		StartedAt: time.Now(),
	})

	t.Setenv("DOROTHY_ADDR", envSrv.URL)
	t.Setenv("DOROTHY_TOKEN", "env-tok")
	t.Setenv("DOROTHY_HOME", dataDir)
	t.Setenv("DORO_HOME", t.TempDir())

	// Explicit --addr / --token (also verify flags AFTER subcommand work).
	code, out, errOut := runCLI(t, "", "status", "--addr", flagSrv.URL, "--token", "flag-tok")
	if code != 0 {
		t.Fatalf("flag discovery failed: exit=%d stderr=%q", code, errOut)
	}
	if len(*flagReqs) != 1 || (*flagReqs)[0].Auth != "Bearer flag-tok" {
		t.Fatalf("expected request to flagSrv with Bearer flag-tok, got %+v", *flagReqs)
	}
	if !strings.Contains(out, `"active_agreements": 3`) {
		t.Fatalf("unexpected stdout: %s", out)
	}

	// 2. Env DOROTHY_ADDR + DOROTHY_TOKEN beats ipc.json.
	code, out, errOut = runCLI(t, "", "status")
	if code != 0 {
		t.Fatalf("env discovery failed: exit=%d stderr=%q", code, errOut)
	}
	if len(*envReqs) != 1 || (*envReqs)[0].Auth != "Bearer env-tok" {
		t.Fatalf("expected request to envSrv with Bearer env-tok, got %+v", *envReqs)
	}
	if !strings.Contains(out, `"active_agreements": 2`) {
		t.Fatalf("unexpected stdout: %s", out)
	}

	// 3. Fallback to <data-dir>/ipc.json via DOROTHY_HOME when env addr/token unset.
	t.Setenv("DOROTHY_ADDR", "")
	t.Setenv("DOROTHY_TOKEN", "")
	code, out, errOut = runCLI(t, "", "status")
	if code != 0 {
		t.Fatalf("DOROTHY_HOME ipc.json discovery failed: exit=%d stderr=%q", code, errOut)
	}
	if len(*fileReqs) != 1 || (*fileReqs)[0].Auth != "Bearer file-tok" {
		t.Fatalf("expected request to fileSrv with Bearer file-tok, got %+v", *fileReqs)
	}
	if !strings.Contains(out, `"active_agreements": 1`) {
		t.Fatalf("unexpected stdout: %s", out)
	}

	// 4. Unrelated DORO_HOME is ignored (reserved for the separate doro repo).
	t.Setenv("DOROTHY_HOME", dataDir)
	code, _, errOut = runCLI(t, "", "status")
	if code != 0 {
		t.Fatalf("DOROTHY_HOME ipc.json discovery failed: exit=%d stderr=%q", code, errOut)
	}

	// 5. Explicit --data-dir overrides DOROTHY_HOME.
	otherDir := t.TempDir()
	code, _, errOut = runCLI(t, "", "--data-dir", otherDir, "status")
	if code == 0 || !strings.Contains(errOut, filepath.Join(otherDir, "ipc.json")) {
		t.Fatalf("expected missing ipc.json error for --data-dir, got code=%d stderr=%q", code, errOut)
	}
}

func TestAgreementCommandsAndInputModes(t *testing.T) {
	const tok = "secret-tok"
	srv, reqs := startTestIPCServer(t, tok, func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/agreements":
			_ = json.NewEncoder(w).Encode([]model.Agreement{{ID: "a1", Text: "rule 1", SourceMsgID: "2026-12-17#001", Active: true}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/agreements":
			var in model.AgreementAddRequest
			if err := json.Unmarshal(rec.Body, &in); err != nil {
				t.Fatalf("decode AgreementAddRequest: %v", err)
			}
			_ = json.NewEncoder(w).Encode(model.Agreement{
				ID:          "a2",
				Text:        in.Text,
				SourceMsgID: in.SourceMsgID,
				SourceQuote: in.SourceQuote,
				Active:      true,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/agreements/a2/remove":
			_ = json.NewEncoder(w).Encode(model.Agreement{ID: "a2", Active: false})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	})
	t.Setenv("DOROTHY_ADDR", srv.URL)
	t.Setenv("DOROTHY_TOKEN", tok)

	// agreement list --all
	code, out, errOut := runCLI(t, "", "agreement", "list", "--all")
	if code != 0 {
		t.Fatalf("agreement list failed: %d %s", code, errOut)
	}
	if (*reqs)[0].Query != "all=true" || !strings.Contains(out, `"a1"`) {
		t.Fatalf("unexpected list req/out: req=%+v out=%s", (*reqs)[0], out)
	}

	// agreement add --text
	code, _, errOut = runCLI(t, "", "agreement", "add", "--source-msg", "2026-12-17#001", "--text", "concise updates")
	if code != 0 {
		t.Fatalf("agreement add --text failed: %d %s", code, errOut)
	}
	var addReq model.AgreementAddRequest
	_ = json.Unmarshal((*reqs)[1].Body, &addReq)
	if addReq.Text != "concise updates" || addReq.SourceMsgID != "2026-12-17#001" {
		t.Fatalf("unexpected addReq: %+v", addReq)
	}

	// agreement add --stdin with Chinese, quotes, internal newline, and trailing backslash + CRLF
	tricky := "你好\"Dorothy\"\n路径 C:\\Users\\guest\\test\\"
	code, _, errOut = runCLI(t, tricky+"\r\n", "agreement", "add", "--source-msg", "2026-12-17#002", "--stdin")
	if code != 0 {
		t.Fatalf("agreement add --stdin failed: %d %s", code, errOut)
	}
	_ = json.Unmarshal((*reqs)[2].Body, &addReq)
	if addReq.Text != tricky {
		t.Fatalf("--stdin text mangled:\ngot:  %q\nwant: %q", addReq.Text, tricky)
	}

	// agreement add --file
	filePath := filepath.Join(t.TempDir(), "rule.txt")
	if err := os.WriteFile(filePath, []byte(tricky+"\n"), 0o644); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	code, _, errOut = runCLI(t, "", "agreement", "add", "--source-msg", "2026-12-17#003", "--file", filePath)
	if code != 0 {
		t.Fatalf("agreement add --file failed: %d %s", code, errOut)
	}
	_ = json.Unmarshal((*reqs)[3].Body, &addReq)
	if addReq.Text != tricky {
		t.Fatalf("--file text mangled:\ngot:  %q\nwant: %q", addReq.Text, tricky)
	}

	// agreement add --json-stdin
	jsonPayload := `{"source_msg_id":"2026-12-17#004","text":"JSON\"换行\n\\尾斜杠\\","source_quote":"orig"}`
	code, _, errOut = runCLI(t, jsonPayload, "agreement", "add", "--json-stdin")
	if code != 0 {
		t.Fatalf("agreement add --json-stdin failed: %d %s", code, errOut)
	}
	_ = json.Unmarshal((*reqs)[4].Body, &addReq)
	if addReq.SourceMsgID != "2026-12-17#004" || addReq.Text != "JSON\"换行\n\\尾斜杠\\" || addReq.SourceQuote != "orig" {
		t.Fatalf("--json-stdin decoded wrongly: %+v", addReq)
	}

	// agreement remove --id
	code, out, errOut = runCLI(t, "", "agreement", "remove", "--id", "a2")
	if code != 0 || !strings.Contains(out, `"active": false`) {
		t.Fatalf("agreement remove failed: %d err=%s out=%s", code, errOut, out)
	}
}

func TestCognitionCommands(t *testing.T) {
	const tok = "cog-tok"
	srv, reqs := startTestIPCServer(t, tok, func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/cognitions":
			_ = json.NewEncoder(w).Encode([]model.Cognition{{ID: "c1", Text: "prefers Go", Version: 1, Active: true}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/cognitions/c1/history":
			_ = json.NewEncoder(w).Encode([]model.CognitionVersion{
				{Version: 1, Text: "v1", Reason: "init"},
				{Version: 2, Text: "v2", Reason: "updated"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/cognitions":
			var in model.CognitionAddRequest
			_ = json.Unmarshal(rec.Body, &in)
			_ = json.NewEncoder(w).Encode(model.Cognition{ID: "c2", Text: in.Text, Pinned: in.Pinned, Version: 1, Active: true})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/cognitions/c2":
			var in model.CognitionUpdateRequest
			_ = json.Unmarshal(rec.Body, &in)
			_ = json.NewEncoder(w).Encode(model.Cognition{ID: "c2", Text: in.Text, Version: 2, Active: true})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/cognitions/c2/remove":
			_ = json.NewEncoder(w).Encode(model.Cognition{ID: "c2", Active: false})
		default:
			t.Fatalf("unexpected cognition request: %s %s", r.Method, r.URL.String())
		}
	})
	t.Setenv("DOROTHY_ADDR", srv.URL)
	t.Setenv("DOROTHY_TOKEN", tok)

	if code, _, errOut := runCLI(t, "", "cognition", "list"); code != 0 {
		t.Fatalf("cognition list: %d %s", code, errOut)
	}
	if code, out, errOut := runCLI(t, "", "cognition", "history", "--id", "c1"); code != 0 || !strings.Contains(out, `"version": 2`) {
		t.Fatalf("cognition history: %d err=%s out=%s", code, errOut, out)
	}
	if code, _, errOut := runCLI(t, "", "cognition", "add", "--text", "likes tea", "--reason", "observed", "--pinned"); code != 0 {
		t.Fatalf("cognition add: %d %s", code, errOut)
	}
	var addReq model.CognitionAddRequest
	_ = json.Unmarshal((*reqs)[2].Body, &addReq)
	if !addReq.Pinned || addReq.Reason != "observed" || addReq.Text != "likes tea" {
		t.Fatalf("unexpected cognition add body: %+v", addReq)
	}
	if code, _, errOut := runCLI(t, "likes green tea\n", "cognition", "update", "--id", "c2", "--stdin", "--reason", "refined"); code != 0 {
		t.Fatalf("cognition update: %d %s", code, errOut)
	}
	var updReq model.CognitionUpdateRequest
	_ = json.Unmarshal((*reqs)[3].Body, &updReq)
	if updReq.Text != "likes green tea" || updReq.Reason != "refined" || updReq.Pinned != nil {
		t.Fatalf("unexpected cognition update body: %+v", updReq)
	}
	if code, _, errOut := runCLI(t, "", "cognition", "remove", "--id", "c2"); code != 0 {
		t.Fatalf("cognition remove: %d %s", code, errOut)
	}
}

func TestHistoryCommandsFlagsAfterPositionalAndHashEscaping(t *testing.T) {
	const tok = "hist-tok"
	srv, reqs := startTestIPCServer(t, tok, func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/history/recent":
			_ = json.NewEncoder(w).Encode([]model.HistoryMessage{{ID: "2026-12-17#001", Speaker: model.SpeakerMaster, Text: "hi"}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/history/search":
			_ = json.NewEncoder(w).Encode([]model.HistorySearchHit{{MsgID: "2026-12-17#001", Snippet: "hello"}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/history/msg/2026-12-17#001":
			_ = json.NewEncoder(w).Encode(model.HistoryMessage{ID: "2026-12-17#001", Speaker: model.SpeakerMaster, Text: "exact text"})
		default:
			t.Fatalf("unexpected history request: method=%s path=%q rawURI=%q", r.Method, r.URL.Path, rec.EscapedURI)
		}
	})
	t.Setenv("DOROTHY_ADDR", srv.URL)
	t.Setenv("DOROTHY_TOKEN", tok)

	// history recent --limit 10
	code, _, errOut := runCLI(t, "", "history", "recent", "--limit", "10")
	if code != 0 || (*reqs)[0].Query != "limit=10" {
		t.Fatalf("history recent failed: code=%d err=%s req=%+v", code, errOut, (*reqs)[0])
	}

	// history search <query> --limit 5 (flags AFTER positional!)
	code, _, errOut = runCLI(t, "", "history", "search", "Dorothy", "--limit", "5")
	if code != 0 {
		t.Fatalf("history search failed: code=%d err=%s", code, errOut)
	}
	parsedQ, err := url.ParseQuery((*reqs)[1].Query)
	if err != nil || parsedQ.Get("q") != "Dorothy" || parsedQ.Get("limit") != "5" {
		t.Fatalf("history search query mismatch: %q -> %+v (err=%v)", (*reqs)[1].Query, parsedQ, err)
	}

	// history search --query <q>
	code, _, errOut = runCLI(t, "", "history", "search", "--query", "中文 关键词", "--limit", "3")
	if code != 0 {
		t.Fatalf("history search --query failed: code=%d err=%s", code, errOut)
	}
	parsedQ2, err := url.ParseQuery((*reqs)[2].Query)
	if err != nil || parsedQ2.Get("q") != "中文 关键词" || parsedQ2.Get("limit") != "3" {
		t.Fatalf("history search --query mismatch: %+v (err=%v)", parsedQ2, err)
	}

	// history get 2026-12-17#001 (# MUST be escaped as %23 on wire!)
	code, out, errOut := runCLI(t, "", "history", "get", "2026-12-17#001")
	if code != 0 {
		t.Fatalf("history get positional failed: code=%d err=%s", code, errOut)
	}
	if (*reqs)[3].EscapedURI != "/v1/history/msg/2026-12-17%23001" {
		t.Fatalf("expected # to be path-escaped as %%23, got EscapedURI=%q", (*reqs)[3].EscapedURI)
	}
	if !strings.Contains(out, `"exact text"`) {
		t.Fatalf("unexpected history get output: %s", out)
	}

	// history get --id 2026-12-17#001
	code, _, errOut = runCLI(t, "", "history", "get", "--id", "2026-12-17#001")
	if code != 0 || (*reqs)[4].EscapedURI != "/v1/history/msg/2026-12-17%23001" {
		t.Fatalf("history get --id failed: code=%d err=%s req=%+v", code, errOut, (*reqs)[4])
	}
}

func TestReminderCommands(t *testing.T) {
	const tok = "rem-tok"
	srv, reqs := startTestIPCServer(t, tok, func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/reminders":
			_ = json.NewEncoder(w).Encode([]model.Reminder{{ID: "r1", Text: "stretch", Status: model.ReminderActive}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/reminders":
			var in model.ReminderAddRequest
			_ = json.Unmarshal(rec.Body, &in)
			_ = json.NewEncoder(w).Encode(model.Reminder{ID: "r2", Text: in.Text, CronExpr: in.CronExpr, Status: model.ReminderActive})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/reminders/r2/pause":
			_ = json.NewEncoder(w).Encode(model.Reminder{ID: "r2", Status: model.ReminderPaused})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/reminders/r2/resume":
			_ = json.NewEncoder(w).Encode(model.Reminder{ID: "r2", Status: model.ReminderActive})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/reminders/r2/delete":
			_ = json.NewEncoder(w).Encode(model.Reminder{ID: "r2", Status: model.ReminderCancelled})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/reminders/triggers":
			_ = json.NewEncoder(w).Encode([]model.ReminderTrigger{{ID: "r2@2026-12-18T00:00:00Z", ReminderID: "r2", Status: model.ReminderTriggerConfirmed, Delivery: model.ReminderDeliveryPendingView}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/reminders/triggers/r2@2026-12-18T00:00:00Z/ack":
			_ = json.NewEncoder(w).Encode(model.ReminderTrigger{ID: "r2@2026-12-18T00:00:00Z", ReminderID: "r2", Status: model.ReminderTriggerConfirmed, Delivery: model.ReminderDeliveryViewed})
		default:
			t.Fatalf("unexpected reminder request: %s %s", r.Method, r.URL.String())
		}
	})
	t.Setenv("DOROTHY_ADDR", srv.URL)
	t.Setenv("DOROTHY_TOKEN", tok)

	if code, _, errOut := runCLI(t, "", "reminder", "list", "--all"); code != 0 || (*reqs)[0].Query != "all=true" {
		t.Fatalf("reminder list failed: code=%d err=%s", code, errOut)
	}
	if code, _, errOut := runCLI(t, "喝水提醒", "reminder", "add", "--when", "+20m", "--stdin"); code != 0 {
		t.Fatalf("reminder add --when failed: code=%d err=%s", code, errOut)
	}
	var r1 model.ReminderAddRequest
	_ = json.Unmarshal((*reqs)[1].Body, &r1)
	if r1.When != "+20m" || r1.Text != "喝水提醒" {
		t.Fatalf("unexpected reminder add --when: %+v", r1)
	}
	if code, _, errOut := runCLI(t, `{"cron_expr":"0 9 * * *","text":"早报"}`, "reminder", "add", "--json-stdin"); code != 0 {
		t.Fatalf("reminder add --json-stdin failed: code=%d err=%s", code, errOut)
	}
	var r2 model.ReminderAddRequest
	_ = json.Unmarshal((*reqs)[2].Body, &r2)
	if r2.CronExpr != "0 9 * * *" || r2.Text != "早报" {
		t.Fatalf("unexpected reminder add --json-stdin: %+v", r2)
	}
	if code, _, errOut := runCLI(t, "", "reminder", "add", "--cron", "0 8 * * 1-5", "--tz", "Asia/Shanghai", "--missed-policy", "catch_up", "--text", "工作日早八"); code != 0 {
		t.Fatalf("reminder add --tz/--missed-policy failed: code=%d err=%s", code, errOut)
	}
	var r3 model.ReminderAddRequest
	_ = json.Unmarshal((*reqs)[3].Body, &r3)
	if r3.CronExpr != "0 8 * * 1-5" || r3.Timezone != "Asia/Shanghai" || r3.MissedPolicy != model.ReminderMissedCatchUp {
		t.Fatalf("unexpected reminder add options: %+v", r3)
	}
	if code, _, errOut := runCLI(t, "", "reminder", "pause", "--id", "r2"); code != 0 {
		t.Fatalf("reminder pause failed: code=%d err=%s", code, errOut)
	}
	if code, _, errOut := runCLI(t, "", "reminder", "resume", "--id", "r2"); code != 0 {
		t.Fatalf("reminder resume failed: code=%d err=%s", code, errOut)
	}
	if code, _, errOut := runCLI(t, "", "reminder", "delete", "--id", "r2"); code != 0 {
		t.Fatalf("reminder delete failed: code=%d err=%s", code, errOut)
	}
	if code, _, errOut := runCLI(t, "", "reminder", "triggers", "--reminder", "r2", "--pending-view"); code != 0 {
		t.Fatalf("reminder triggers failed: code=%d err=%s", code, errOut)
	}
	trigReq := (*reqs)[len(*reqs)-1]
	if trigReq.Query != "pending_view=true&reminder_id=r2" {
		t.Fatalf("unexpected reminder triggers query: %q", trigReq.Query)
	}
	if code, _, errOut := runCLI(t, "", "reminder", "triggers", "--reminder", "r2", "--pending-view", "--limit", "5"); code != 0 {
		t.Fatalf("reminder triggers --limit failed: code=%d err=%s", code, errOut)
	}
	trigLimitReq := (*reqs)[len(*reqs)-1]
	if trigLimitReq.Query != "limit=5&pending_view=true&reminder_id=r2" {
		t.Fatalf("unexpected reminder triggers --limit query: %q", trigLimitReq.Query)
	}
	if code, _, errOut := runCLI(t, "", "reminder", "ack", "--id", "r2@2026-12-18T00:00:00Z"); code != 0 {
		t.Fatalf("reminder ack failed: code=%d err=%s", code, errOut)
	}
}

func TestAllBrowserActionsSegmentAndDream(t *testing.T) {
	const tok = "br-tok"
	var gotActions []model.BrowserActionRequest
	srv, reqs := startTestIPCServer(t, tok, func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/browser/action":
			var in model.BrowserActionRequest
			if err := json.Unmarshal(rec.Body, &in); err != nil {
				t.Fatalf("decode BrowserActionRequest: %v", err)
			}
			gotActions = append(gotActions, in)
			resp := model.BrowserActionResponse{
				OK:     true,
				Action: in.Action,
				URL:    in.URL,
			}
			if in.Action == "snapshot" {
				resp.Content = "<external-content-abcd1234>yaml</external-content-abcd1234>"
				resp.Wrapped = true
			}
			if in.Action == "screenshot" {
				resp.ScreenshotPath = in.OutPath
				if resp.ScreenshotPath == "" {
					resp.ScreenshotPath = "/tmp/shot.png"
				}
			}
			_ = json.NewEncoder(w).Encode(resp)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/segment/rotate":
			_ = json.NewEncoder(w).Encode(model.SegmentState{SegmentID: "seg-002", NeedsRotation: false})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/dream/trigger":
			_ = json.NewEncoder(w).Encode(model.DreamTriggerResponse{Triggered: true})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	})
	t.Setenv("DOROTHY_ADDR", srv.URL)
	t.Setenv("DOROTHY_TOKEN", tok)

	cases := []struct {
		args  []string
		stdin string
		check func(t *testing.T, req model.BrowserActionRequest)
	}{
		{
			args: []string{"browser", "navigate", "https://example.com"},
			check: func(t *testing.T, req model.BrowserActionRequest) {
				if req.Action != "navigate" || req.URL != "https://example.com" {
					t.Fatalf("navigate mismatch: %+v", req)
				}
			},
		},
		{
			args: []string{"browser", "navigate", "--url", "https://example.org"},
			check: func(t *testing.T, req model.BrowserActionRequest) {
				if req.Action != "navigate" || req.URL != "https://example.org" {
					t.Fatalf("navigate --url mismatch: %+v", req)
				}
			},
		},
		{
			args: []string{"browser", "snapshot"},
			check: func(t *testing.T, req model.BrowserActionRequest) {
				if req.Action != "snapshot" {
					t.Fatalf("snapshot mismatch: %+v", req)
				}
			},
		},
		{
			args: []string{"browser", "click", "--target", "e12"},
			check: func(t *testing.T, req model.BrowserActionRequest) {
				if req.Action != "click" || req.Target != "e12" {
					t.Fatalf("click mismatch: %+v", req)
				}
			},
		},
		{
			args:  []string{"browser", "type", "--target", "e5", "--stdin", "--submit"},
			stdin: "hello \"world\"\n",
			check: func(t *testing.T, req model.BrowserActionRequest) {
				if req.Action != "type" || req.Target != "e5" || req.Text != `hello "world"` || !req.Submit {
					t.Fatalf("type mismatch: %+v", req)
				}
			},
		},
		{
			args: []string{"browser", "press-key", "--key", "Enter"},
			check: func(t *testing.T, req model.BrowserActionRequest) {
				if req.Action != "press_key" || req.Key != "Enter" {
					t.Fatalf("press-key mismatch: %+v", req)
				}
			},
		},
		{
			args: []string{"browser", "screenshot", "--out", "shot.png", "--full-page", "--scale", "device"},
			check: func(t *testing.T, req model.BrowserActionRequest) {
				if req.Action != "screenshot" || req.OutPath != "shot.png" || !req.FullPage || req.Scale != "device" {
					t.Fatalf("screenshot mismatch: %+v", req)
				}
			},
		},
		{
			args: []string{"browser", "back"},
			check: func(t *testing.T, req model.BrowserActionRequest) {
				if req.Action != "back" {
					t.Fatalf("back mismatch: %+v", req)
				}
			},
		},
		{
			args: []string{"browser", "tabs"},
			check: func(t *testing.T, req model.BrowserActionRequest) {
				if req.Action != "tabs" {
					t.Fatalf("tabs mismatch: %+v", req)
				}
			},
		},
		{
			args:  []string{"browser", "eval", "--stdin"},
			stdin: "() => document.title\n",
			check: func(t *testing.T, req model.BrowserActionRequest) {
				if req.Action != "eval" || req.Script != "() => document.title" {
					t.Fatalf("eval mismatch: %+v", req)
				}
			},
		},
		{
			args: []string{"browser", "close"},
			check: func(t *testing.T, req model.BrowserActionRequest) {
				if req.Action != "close" {
					t.Fatalf("close mismatch: %+v", req)
				}
			},
		},
	}

	for i, tc := range cases {
		code, out, errOut := runCLI(t, tc.stdin, tc.args...)
		if code != 0 {
			t.Fatalf("browser case %d (%v) failed: code=%d err=%s", i, tc.args, code, errOut)
		}
		if !strings.Contains(out, `"ok": true`) {
			t.Fatalf("browser case %d output missing ok:true: %s", i, out)
		}
		tc.check(t, gotActions[i])
	}

	// segment rotate
	code, out, errOut := runCLI(t, "", "segment", "rotate", "--reason", "manual", "--force")
	if code != 0 || !strings.Contains(out, `"seg-002"`) {
		t.Fatalf("segment rotate failed: code=%d err=%s out=%s", code, errOut, out)
	}
	var rotReq model.RotateRequest
	_ = json.Unmarshal((*reqs)[len(*reqs)-1].Body, &rotReq)
	if rotReq.Reason != "manual" || !rotReq.Force {
		t.Fatalf("unexpected RotateRequest: %+v", rotReq)
	}

	// dream trigger
	code, out, errOut = runCLI(t, "", "dream", "trigger")
	if code != 0 || !strings.Contains(out, `"triggered": true`) {
		t.Fatalf("dream trigger failed: code=%d err=%s out=%s", code, errOut, out)
	}
}

func TestIPCErrorAndUsageErrorsExitNonZero(t *testing.T) {
	srv, _ := startTestIPCServer(t, "good-tok", func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(model.IPCError{
			Code:  "invalid_source_msg",
			Error: "source_msg_id must refer to a master message",
		})
	})
	t.Setenv("DOROTHY_ADDR", srv.URL)
	t.Setenv("DOROTHY_TOKEN", "good-tok")

	// 1. Server IPCError returns exit code != 0 and prints error code + message to stderr.
	code, out, errOut := runCLI(t, "", "agreement", "add", "--source-msg", "bad-id", "--text", "rule")
	if code == 0 {
		t.Fatalf("expected non-zero exit on IPC error, got 0 (out=%s)", out)
	}
	if !strings.Contains(errOut, "invalid_source_msg") || !strings.Contains(errOut, "source_msg_id must refer to a master message") {
		t.Fatalf("stderr missing IPCError details: %q", errOut)
	}

	// 2. Unauthorized (401) returns exit code != 0.
	code, _, errOut = runCLI(t, "", "--token", "wrong-tok", "status")
	if code == 0 || !strings.Contains(errOut, "unauthorized") {
		t.Fatalf("expected unauthorized error, got code=%d stderr=%q", code, errOut)
	}

	// 3. Conflicting input flags return usage error (exit != 0).
	code, _, errOut = runCLI(t, "", "agreement", "add", "--source-msg", "2026-12-17#001", "--text", "a", "--stdin")
	if code == 0 || !strings.Contains(errOut, "only one") {
		t.Fatalf("expected conflicting input flag error, got code=%d stderr=%q", code, errOut)
	}

	// 4. Invalid screenshot scale returns usage error.
	code, _, errOut = runCLI(t, "", "browser", "screenshot", "--scale", "retina")
	if code == 0 || !strings.Contains(errOut, "css or device") {
		t.Fatalf("expected invalid scale error, got code=%d stderr=%q", code, errOut)
	}
}

func TestCLIMessageWithdraw(t *testing.T) {
	srv, reqs := startTestIPCServer(t, "good-tok", func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"action":"message.withdraw","changed":true,"data":{"msg_id":"2026-12-18#001","status":"withdrawn"}}`))
	})
	t.Setenv("DOROTHY_ADDR", srv.URL)
	t.Setenv("DOROTHY_TOKEN", "good-tok")

	code, out, errOut := runCLI(t, "", "message", "withdraw", "--id", "2026-12-18#001")
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr=%q)", code, errOut)
	}
	if len(*reqs) != 1 || (*reqs)[0].Method != http.MethodPost || (*reqs)[0].Path != "/v1/messages/2026-12-18#001/withdraw" {
		t.Fatalf("unexpected requests: %+v", *reqs)
	}
	if !strings.Contains(out, `"withdrawn"`) {
		t.Fatalf("unexpected stdout: %s", out)
	}
}
