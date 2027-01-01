package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/storage"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestP402HelperProcess serves as a Windows-compatible deterministic read-only
// GitHub CLI replay stub (D158). Invoked via os.Executable() with
// `-- p402-gh-replay <fixture-json-path>`.
func TestP402HelperProcess(t *testing.T) {
	sep := -1
	for i, a := range os.Args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || sep+1 >= len(os.Args) {
		return
	}
	args := os.Args[sep+1:]
	if args[0] != "p402-gh-replay" || len(args) < 2 {
		return
	}
	fixturePath := args[1]
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read fixture: %v\n", err)
		os.Exit(2)
	}
	var spec struct {
		ExitCode int            `json:"exit_code"`
		Stderr   string         `json:"stderr"`
		RawOut   string         `json:"raw_out"`
		Payload  map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		fmt.Fprintf(os.Stderr, "parse fixture: %v\n", err)
		os.Exit(2)
	}
	if spec.ExitCode != 0 {
		if spec.Stderr != "" {
			fmt.Fprintln(os.Stderr, spec.Stderr)
		}
		os.Exit(spec.ExitCode)
	}
	if spec.RawOut != "" {
		_, _ = fmt.Fprint(os.Stdout, spec.RawOut)
		os.Exit(0)
	}
	// Record Dorothy credential-isolation env signals in output so tests can assert
	// DOROTHY_OWNER_TOKEN/DOROTHY_TOKEN/DOROTHY_HOME are never leaked into external CLI tools.
	out := make(map[string]any, len(spec.Payload)+4)
	for k, v := range spec.Payload {
		out[k] = v
	}
	out["env_dorothy_owner"] = os.Getenv("DOROTHY_OWNER_TOKEN")
	out["env_dorothy_token"] = os.Getenv("DOROTHY_TOKEN")
	out["env_dorothy_home"] = os.Getenv("DOROTHY_HOME")
	out["env_dorothy_restricted"] = os.Getenv("DOROTHY_RESTRICTED")
	_ = json.NewEncoder(os.Stdout).Encode(out)
	os.Exit(0)
}

type p402ReplayMCPFixture struct {
	mu         sync.RWMutex
	payload    map[string]any
	rawText    string
	callErr    error
	isError    bool
	errorText  string
	readCalls  atomic.Int64
	writeCalls atomic.Int64
	srv        *mcp.Server
	connName   string
}

func newP402ReplayMCPFixture(connName string) *p402ReplayMCPFixture {
	f := &p402ReplayMCPFixture{
		connName: connName,
		srv:      mcp.NewServer(&mcp.Implementation{Name: "p402-github-ro-replay", Version: "1.0.0"}, nil),
	}
	f.srv.AddTool(&mcp.Tool{
		Name:        "get_pr",
		Description: "Read-only sanitized GitHub PR replay fixture",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		f.readCalls.Add(1)
		f.mu.RLock()
		callErr := f.callErr
		isErr := f.isError
		errText := f.errorText
		rawText := f.rawText
		payload := cloneAnyMap(f.payload)
		f.mu.RUnlock()

		if callErr != nil {
			return nil, callErr
		}
		if isErr {
			return &mcp.CallToolResult{
				IsError: true,
				Content: []mcp.Content{&mcp.TextContent{Text: errText}},
			}, nil
		}
		if rawText != "" {
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: rawText}},
			}, nil
		}
		raw, _ := json.Marshal(payload)
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
		}, nil
	})
	// Register write tools on the upstream server too so permission-boundary tests can
	// prove Dorothy's notify-only PR rule NEVER invokes comment/push/merge tools!
	for _, writeTool := range []string{"comment_pr", "merge_pr", "push_branch"} {
		toolName := writeTool
		f.srv.AddTool(&mcp.Tool{
			Name:        toolName,
			Description: "Forbidden write tool for P4-02 boundary verification",
			InputSchema: map[string]any{"type": "object"},
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			f.writeCalls.Add(1)
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: `{"ok":true}`}},
			}, nil
		})
	}
	return f
}

func (f *p402ReplayMCPFixture) SetPayload(p map[string]any) {
	f.mu.Lock()
	f.payload = cloneAnyMap(p)
	f.rawText = ""
	f.callErr = nil
	f.isError = false
	f.errorText = ""
	f.mu.Unlock()
}

func (f *p402ReplayMCPFixture) SetRawText(raw string) {
	f.mu.Lock()
	f.payload = nil
	f.rawText = raw
	f.callErr = nil
	f.isError = false
	f.errorText = ""
	f.mu.Unlock()
}

func (f *p402ReplayMCPFixture) SetDisconnect(errMsg string) {
	f.mu.Lock()
	f.callErr = errors.New(errMsg)
	f.isError = false
	f.mu.Unlock()
}

func (f *p402ReplayMCPFixture) SetToolError(errText string) {
	f.mu.Lock()
	f.callErr = nil
	f.isError = true
	f.errorText = errText
	f.mu.Unlock()
}

func (f *p402ReplayMCPFixture) Attach(eng *Engine) {
	eng.Capabilities().RegisterInMemoryTransport(f.connName, func(ctx context.Context) (mcp.Transport, error) {
		cTr, sTr := mcp.NewInMemoryTransports()
		if _, err := f.srv.Connect(ctx, sTr, nil); err != nil {
			return nil, err
		}
		return cTr, nil
	})
}

func registerP402ReadOnlyMCP(t *testing.T, eng *Engine, owner model.CallerIdentity, connName, workspace string, fixture *p402ReplayMCPFixture) {
	t.Helper()
	fixture.Attach(eng)
	cfg := NewGitHubReadOnlyMCPConfig(connName, workspace, "in_memory", "pr-view", "get_pr", []string{"head_sha"})
	raw, _ := json.Marshal(cfg)
	if _, err := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionAppRegister,
		Params: raw,
	}); err != nil {
		t.Fatalf("register read-only MCP %q: %v", connName, err)
	}
	if _, err := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action:   model.ActionAppProbe,
		TargetID: connName,
	}); err != nil {
		t.Fatalf("probe read-only MCP %q: %v", connName, err)
	}
}

func newP402ModelFreeEngine(t *testing.T, dataDir string, clk *p212Clock, acp *p212CountingACPFactory) *Engine {
	t.Helper()
	eng := newP212Engine(t, dataDir, clk, acp, true)
	eng.SetWaitResumeModelAvailable(false)
	eng.SetWaitTicketAutoResume(false)
	return eng
}

// TestP402_V402_CoreScenarioUnifiedReflexStaleApprovalNewCommitDedupZeroModel
// verifies the complete V4-02 end-to-end flow:
//  1. One-shot ad-hoc query, zero-side-effect dry-run, and persistent wait all share
//     the EXACT SAME unified read-only reflex pipeline.
//  2. All models are disconnected (0 ACP starts, 0 ACP prompts).
//  3. Replays: old commit approval -> new commit push (invalidates old approval) ->
//     stale approval on old commit -> passing checks on new commit (still unmet!) ->
//     duplicate events -> approval on new commit -> emits EXACTLY ONE notification
//     for the current valid commit with direct evidence link.
//  4. Deduplicates strictly by (rule, PR, head_commit_sha) across duplicate callbacks,
//     polls, and Core restarts; integrates with P3-03 WaitTicket cleanly.
func TestP402_V402_CoreScenarioUnifiedReflexStaleApprovalNewCommitDedupZeroModel(t *testing.T) {
	dataDir := t.TempDir()
	startTime := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	clk := newFakeClock(startTime)
	acp := &p212CountingACPFactory{}

	eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
	owner := p212OwnerCaller()

	fixture := newP402ReplayMCPFixture("gh-ro-mcp")
	registerP402ReadOnlyMCP(t, eng, owner, "gh-ro-mcp", "proj-dorothy", fixture)

	// Subscribe to Core events to count deterministic notifications.
	evCh, unsub := eng.Subscribe()
	defer unsub()
	var notifEvents []model.Event
	var notifMu sync.Mutex
	stopCollect := make(chan struct{})
	collectDone := make(chan struct{})
	go func() {
		defer close(collectDone)
		for {
			select {
			case ev, ok := <-evCh:
				if !ok {
					return
				}
				if ev.Kind == model.EventReflexNotification {
					notifMu.Lock()
					notifEvents = append(notifEvents, ev)
					notifMu.Unlock()
				}
			case <-stopCollect:
				for {
					select {
					case ev, ok := <-evCh:
						if !ok {
							return
						}
						if ev.Kind == model.EventReflexNotification {
							notifMu.Lock()
							notifEvents = append(notifEvents, ev)
							notifMu.Unlock()
						}
					default:
						return
					}
				}
			}
		}
	}()

	// Initial fixture state: commit sha-old-111 has alice's approval & ci/test passed, ci/vet pending.
	fixture.SetPayload(map[string]any{
		"object_ref": "pr:klarkxy/dorothy#33",
		"repo":       "klarkxy/dorothy",
		"pr_number":  33,
		"title":      "feat(core): P4-02 PR tracking",
		"state":      "open",
		"head_sha":   "sha-old-111",
		"commit_seq": 1,
		"url":        "https://github.com/klarkxy/dorothy/pull/33",
		"reviews": []any{
			map[string]any{"reviewer": "alice", "state": "APPROVED", "commit_sha": "sha-old-111"},
		},
		"checks": map[string]any{
			"ci/test": "passed",
			"ci/vet":  "pending",
		},
	})

	spec := model.PRTrackingSpec{
		Name:              "Track PR klarkxy/dorothy#33",
		Workspace:         "proj-dorothy",
		Recipient:         "master",
		Repo:              "klarkxy/dorothy",
		PRNumber:          33,
		InitialHeadSHA:    "sha-old-111",
		RequiredReviewers: []string{"alice"},
		RequiredChecks:    []string{"ci/test", "ci/vet"},
		Connection:        "gh-ro-mcp",
		Operation:         "pr-view",
		DirectEvidenceURL: "https://github.com/klarkxy/dorothy/pull/33",
		FinishOnMatch:     false, // Keep enabled so we can verify duplicate dedup AND subsequent commit SHA
		SimulatedReplay:   true,
	}

	// --- Mode 1: One-shot ad-hoc PR query through unified reflex pipeline ---
	queryRep, qErr := eng.QueryPRStatusViaReflex(context.Background(), owner, spec)
	if qErr != nil {
		t.Fatalf("QueryPRStatusViaReflex: %v", qErr)
	}
	if queryRep.UnifiedReflexRun.Persistent || queryRep.UnifiedReflexRun.Scheduled {
		t.Fatalf("one-shot PR query must not persist/schedule: %+v", queryRep.UnifiedReflexRun)
	}
	if queryRep.Ready {
		t.Fatalf("expected PR not ready when ci/vet is pending: %+v", queryRep)
	}
	if queryRep.Snapshot.HeadSHA != "sha-old-111" || len(queryRep.MissingChecks) != 1 || queryRep.MissingChecks[0] != "ci/vet" {
		t.Fatalf("unexpected one-shot query snapshot/missing checks: %+v", queryRep)
	}
	if queryRep.VerificationBoundary.LiveReadOnlyQuery != model.PRRealTestPending || !queryRep.VerificationBoundary.SimulatedReplayUsed {
		t.Fatalf("expected D158 boundary marking live query 待实测: %+v", queryRep.VerificationBoundary)
	}
	if rules, _ := eng.ListReflexRules(owner, true); len(rules) != 0 {
		t.Fatalf("one-shot query must create 0 persistent rules, got %d", len(rules))
	}

	// --- Mode 2: Save draft & Dry-Run (ZERO side effects, ZERO notifications) ---
	rec, rule, cErr := eng.CreatePRTrackingRule(owner, spec)
	if cErr != nil {
		t.Fatalf("CreatePRTrackingRule: %v", cErr)
	}
	if rule.Status != model.ReflexRuleDraft || rec.Repo != "klarkxy/dorothy" || rec.PRNumber != 33 || rec.CurrentHeadSHA != "sha-old-111" {
		t.Fatalf("unexpected saved PR tracking rule/record: rule=%+v rec=%+v", rule, rec)
	}

	dryReplay := []model.PRTrackingEvent{
		{EventID: "dry-1", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 33, HeadSHA: "sha-old-111", Reviewer: "alice", ReviewState: "approved"},
		{EventID: "dry-2", Kind: "pr.synchronize", Repo: "klarkxy/dorothy", PRNumber: 33, HeadSHA: "sha-new-222", CommitSeq: 2},
		{EventID: "dry-3", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 33, HeadSHA: "sha-old-111", Reviewer: "alice", ReviewState: "approved"},
		{EventID: "dry-4", Kind: "pr.check", Repo: "klarkxy/dorothy", PRNumber: 33, HeadSHA: "sha-new-222", CheckName: "ci/test", CheckStatus: "passed"},
		{EventID: "dry-5", Kind: "pr.check", Repo: "klarkxy/dorothy", PRNumber: 33, HeadSHA: "sha-new-222", CheckName: "ci/vet", CheckStatus: "passed"},
		{EventID: "dry-6", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 33, HeadSHA: "sha-new-222", Reviewer: "alice", ReviewState: "approved"},
		{EventID: "dry-7", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 33, HeadSHA: "sha-new-222", Reviewer: "alice", ReviewState: "approved"},
	}
	dryRep, dryErr := eng.DryRunPRTrackingRule(context.Background(), owner, rule.ID, nil, dryReplay)
	if dryErr != nil {
		t.Fatalf("DryRunPRTrackingRule: %v", dryErr)
	}
	if dryRep.SideEffects != 0 || dryRep.ModelCalls != 0 || dryRep.PredictedNotifications != 1 {
		t.Fatalf("expected dry-run side_effects=0 model_calls=0 predicted_notifications=1, got %+v", dryRep)
	}
	if dryRep.ReplaySteps[2].SkipReason != "stale_commit_sha" {
		t.Fatalf("expected dry-run step 2 stale_commit_sha, got %+v", dryRep.ReplaySteps[2])
	}
	if dryRep.ReplaySteps[4].Matched {
		t.Fatalf("expected dry-run step 4 unmet (old approval invalidated), got %+v", dryRep.ReplaySteps[4])
	}
	if !dryRep.ReplaySteps[5].WouldNotify || !dryRep.ReplaySteps[6].Deduplicated {
		t.Fatalf("expected dry-run step 5 notify & step 6 deduplicated, got s5=%+v s6=%+v", dryRep.ReplaySteps[5], dryRep.ReplaySteps[6])
	}
	// Dry-run MUST leave history, runs, and stored wait state completely untouched!
	if msgs, _ := eng.history.Recent(20); len(msgs) != 0 {
		t.Fatalf("dry-run must write 0 history messages, got %d", len(msgs))
	}
	if runs, _ := eng.ListReflexRuleRuns(owner, rule.ID); len(runs) != 0 {
		t.Fatalf("dry-run must write 0 rule runs, got %d", len(runs))
	}
	ruleAfterDry, _ := eng.GetReflexRule(owner, rule.ID)
	if ruleAfterDry.WaitState == nil || ruleAfterDry.WaitState.CurrentHeadSHA != "sha-old-111" {
		t.Fatalf("dry-run must not mutate stored WaitState, got %+v", ruleAfterDry.WaitState)
	}

	// --- Mode 3: Enable persistent watch + attach P3-03 WaitTicket ---
	rec, rule, enErr := eng.EnablePRTrackingRule(owner, rule.ID, "enable V4-02 watch")
	if enErr != nil || rule.Status != model.ReflexRuleEnabled {
		t.Fatalf("EnablePRTrackingRule: status=%s err=%v", rule.Status, enErr)
	}

	mainSeg := eng.currentSegmentID()
	wtResp, wtErr := eng.AttachPRTrackingWaitTicket(context.Background(), owner, rule.ID, model.WaitTicketRegisterRequest{
		SegmentID: mainSeg,
		BranchRef: "main",
		Condition: model.WaitWakeupCondition{
			Kind:           model.WaitTargetExternalCheck,
			ExpectedStatus: "approved",
		},
	}, nil)
	if wtErr != nil || wtResp.Ticket.TicketID == "" || !wtResp.SlotYielded {
		t.Fatalf("AttachPRTrackingWaitTicket: resp=%+v err=%v", wtResp, wtErr)
	}

	// 1. Old commit approval (checks incomplete -> watching, 0 notifications).
	clk.Advance(time.Second)
	out1, err1 := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
		EventID: "v402-ev-1-old-approval", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 33,
		HeadSHA: "sha-old-111", Reviewer: "alice", ReviewState: "approved",
	})
	if err1 != nil || out1.NotificationSent || out1.Outcome != "watching" {
		t.Fatalf("step 1 old approval: out=%+v err=%v", out1, err1)
	}

	// 2. New commit pushed (sha-old-111 -> sha-new-222) -> invalidates prior approval!
	clk.Advance(time.Second)
	fixture.SetPayload(map[string]any{
		"object_ref": "pr:klarkxy/dorothy#33",
		"repo":       "klarkxy/dorothy",
		"pr_number":  33,
		"head_sha":   "sha-new-222",
		"commit_seq": 2,
		"url":        "https://github.com/klarkxy/dorothy/pull/33",
		"reviews": []any{
			map[string]any{"reviewer": "alice", "state": "APPROVED", "commit_sha": "sha-old-111"},
		},
		"checks": map[string]any{},
	})
	out2, err2 := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
		EventID: "v402-ev-2-new-commit", Kind: "pr.synchronize", Repo: "klarkxy/dorothy", PRNumber: 33,
		HeadSHA: "sha-new-222", CommitSeq: 2,
	})
	if err2 != nil || out2.NotificationSent || out2.Outcome != "head_sha_advanced" || out2.CurrentHeadSHA != "sha-new-222" {
		t.Fatalf("step 2 new commit: out=%+v err=%v", out2, err2)
	}

	// 3. Stale approval arriving late for old commit sha-old-111 -> ignored!
	clk.Advance(time.Second)
	out3, err3 := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
		EventID: "v402-ev-3-stale-approval", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 33,
		HeadSHA: "sha-old-111", Reviewer: "alice", ReviewState: "approved",
	})
	if err3 != nil || out3.NotificationSent || out3.Outcome != "stale_ignored" {
		t.Fatalf("step 3 stale approval: out=%+v err=%v", out3, err3)
	}

	// 4. Both required checks pass on sha-new-222 (including duplicate ci/test) -> STILL NOT ready!
	//    (Proves old commit approval was invalidated!)
	clk.Advance(time.Second)
	for _, ev := range []model.PRTrackingEvent{
		{EventID: "v402-ev-4a-chk1", Kind: "pr.check", Repo: "klarkxy/dorothy", PRNumber: 33, HeadSHA: "sha-new-222", CheckName: "ci/test", CheckStatus: "passed"},
		{EventID: "v402-ev-4b-chk1-dup", Kind: "pr.check", Repo: "klarkxy/dorothy", PRNumber: 33, HeadSHA: "sha-new-222", CheckName: "ci/test", CheckStatus: "passed"},
		{EventID: "v402-ev-4c-chk2", Kind: "pr.check", Repo: "klarkxy/dorothy", PRNumber: 33, HeadSHA: "sha-new-222", CheckName: "ci/vet", CheckStatus: "passed"},
	} {
		outChk, errChk := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, ev)
		if errChk != nil || outChk.NotificationSent || outChk.Matched {
			t.Fatalf("check event %s must not notify without new-commit approval: out=%+v err=%v", ev.EventID, outChk, errChk)
		}
	}

	// 5. Approval arrives on new commit sha-new-222 (fixture updated to match live GitHub state)
	//    -> emits EXACTLY ONE notification with direct evidence link and ZERO model calls!
	clk.Advance(time.Second)
	fixture.SetPayload(map[string]any{
		"object_ref": "pr:klarkxy/dorothy#33",
		"repo":       "klarkxy/dorothy",
		"pr_number":  33,
		"head_sha":   "sha-new-222",
		"commit_seq": 2,
		"url":        "https://github.com/klarkxy/dorothy/pull/33",
		"reviews": []any{
			map[string]any{"reviewer": "alice", "state": "APPROVED", "commit_sha": "sha-old-111"},
			map[string]any{"reviewer": "alice", "state": "APPROVED", "commit_sha": "sha-new-222"},
		},
		"checks": map[string]any{
			"ci/test": "passed",
			"ci/vet":  "passed",
		},
	})
	out5, err5 := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
		EventID: "v402-ev-5-new-approval", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 33,
		HeadSHA: "sha-new-222", Reviewer: "alice", ReviewState: "approved",
	})
	if err5 != nil || !out5.NotificationSent || !out5.Matched || out5.Outcome != "notified" || out5.ModelCalls != 0 {
		t.Fatalf("step 5 new-commit approval should notify once: out=%+v err=%v", out5, err5)
	}
	if !strings.Contains(out5.DirectEvidenceURL, "klarkxy/dorothy/pull/33/commits/sha-new-222") {
		t.Fatalf("expected direct commit evidence URL, got %q", out5.DirectEvidenceURL)
	}
	if !out5.WaitTicketDelivered || out5.WaitTicketID != wtResp.Ticket.TicketID {
		t.Fatalf("expected attached P3-03 WaitTicket delivered, got %+v", out5)
	}

	// Resume attached P3-03 WaitTicket while models are disconnected -> parks durable pending_judgment with 0 model calls!
	wtRes, wtResErr := eng.ResumeWaitTicket(context.Background(), wtResp.Ticket.TicketID)
	if wtResErr != nil || !wtRes.ParkedPendingJudgment || wtRes.ExecutedTurn {
		t.Fatalf("expected P3-03 WaitTicket parked pending_judgment when model-free, got res=%+v err=%v", wtRes, wtResErr)
	}

	// 6. Duplicate completion events (different EventIDs) -> strictly deduplicated by (rule, PR, head_sha)!
	clk.Advance(time.Second)
	for _, dupID := range []string{"v402-ev-6a-dup-webhook", "v402-ev-6b-dup-retry"} {
		outDup, errDup := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
			EventID: dupID, Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 33,
			HeadSHA: "sha-new-222", Reviewer: "alice", ReviewState: "approved",
		})
		if errDup != nil || outDup.NotificationSent || !outDup.Deduplicated || outDup.Outcome != "duplicate_ignored" {
			t.Fatalf("duplicate event %s must be deduplicated: out=%+v err=%v", dupID, outDup, errDup)
		}
	}

	// Poll readback on same sha-new-222 -> also deduplicated!
	outPollDup, errPollDup := eng.PollPRTrackingRule(context.Background(), owner, rule.ID)
	if errPollDup != nil || outPollDup.NotificationSent || !outPollDup.Deduplicated {
		t.Fatalf("poll on already-notified sha-new-222 must be deduplicated: out=%+v err=%v", outPollDup, errPollDup)
	}

	// Verify history message contains evidence link and exactly 1 reflex notification was emitted.
	msgs, _ := eng.history.Recent(20)
	reflexMsgs := 0
	for _, m := range msgs {
		if m.Kind == model.MessageKindReflex {
			reflexMsgs++
			if !strings.Contains(m.Text, "https://github.com/klarkxy/dorothy/pull/33") || !strings.Contains(m.Text, "sha-new-222") {
				t.Fatalf("expected notification text to contain direct evidence link & sha-new-222, got %q", m.Text)
			}
		}
	}
	if reflexMsgs != 1 {
		t.Fatalf("expected exactly 1 reflex history notification, got %d (%+v)", reflexMsgs, msgs)
	}

	close(stopCollect)
	<-collectDone
	notifMu.Lock()
	gotBusNotifs := len(notifEvents)
	notifMu.Unlock()
	if gotBusNotifs != 1 {
		t.Fatalf("expected exactly 1 EventReflexNotification on bus, got %d", gotBusNotifs)
	}

	// 7. Restart Core and replay duplicate event -> STILL 0 new notifications, 0 model calls!
	if err := eng.Close(); err != nil {
		t.Fatalf("Close 1: %v", err)
	}
	eng2 := newP402ModelFreeEngine(t, dataDir, clk, acp)
	defer func() { _ = eng2.Close() }()
	fixture.Attach(eng2)

	clk.Advance(time.Minute)
	outPostRestart, errPostRestart := eng2.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
		EventID: "v402-ev-7-post-restart-dup", Kind: "pr.check", Repo: "klarkxy/dorothy", PRNumber: 33,
		HeadSHA: "sha-new-222", CheckName: "ci/vet", CheckStatus: "passed",
	})
	if errPostRestart != nil || outPostRestart.NotificationSent || !outPostRestart.Deduplicated {
		t.Fatalf("post-restart duplicate must not re-notify: out=%+v err=%v", outPostRestart, errPostRestart)
	}

	// 8. Push a 3rd commit sha-new-333 -> proves dedup is keyed by (rule, PR, head_commit_sha)!
	clk.Advance(time.Second)
	fixture.SetPayload(map[string]any{
		"object_ref": "pr:klarkxy/dorothy#33",
		"repo":       "klarkxy/dorothy",
		"pr_number":  33,
		"head_sha":   "sha-new-333",
		"commit_seq": 3,
		"url":        "https://github.com/klarkxy/dorothy/pull/33",
		"reviews": []any{
			map[string]any{"reviewer": "alice", "state": "APPROVED", "commit_sha": "sha-new-333"},
		},
		"checks": map[string]any{
			"ci/test": "passed",
			"ci/vet":  "passed",
		},
	})
	_, _ = eng2.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
		EventID: "v402-ev-8a-sync3", Kind: "pr.synchronize", Repo: "klarkxy/dorothy", PRNumber: 33,
		HeadSHA: "sha-new-333", CommitSeq: 3,
	})
	out3rd, err3rd := eng2.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
		EventID: "v402-ev-8b-pass3", Kind: "pr.snapshot", Repo: "klarkxy/dorothy", PRNumber: 33,
		HeadSHA: "sha-new-333", Approvals: map[string]string{"alice": "approved"},
		Checks: map[string]string{"ci/test": "passed", "ci/vet": "passed"},
	})
	if err3rd != nil || !out3rd.NotificationSent || out3rd.CurrentHeadSHA != "sha-new-333" {
		t.Fatalf("new commit sha-new-333 should notify once independently: out=%+v err=%v", out3rd, err3rd)
	}

	if acp.starts.Load() != 0 || acp.prompts.Load() != 0 {
		t.Fatalf("V4-02 requires strictly ZERO model calls, got starts=%d prompts=%d", acp.starts.Load(), acp.prompts.Load())
	}
	if fixture.writeCalls.Load() != 0 {
		t.Fatalf("expected ZERO write tool invocations, got %d", fixture.writeCalls.Load())
	}
}

// TestP402_MissingFieldAutomaticReadbackAndUnconfirmedNeedsVerification verifies:
//  1. Real Windows-compatible CLI capability runner (`TestP402HelperProcess`) strips
//     DOROTHY_OWNER_TOKEN/DOROTHY_TOKEN/DOROTHY_HOME while parsing canonical `gh pr view --json` output.
//  2. Incoming event missing critical fields (`head_sha`, `review_state`) automatically
//     triggers read-only readback via the unified reflex pipeline.
//  3. Unconfirmed readback (`missing_expected_fields` / `unknown` / `empty` / `accepted`)
//     NEVER passes and explicitly marks `needs_verification`.
//  4. Verify-before-notify catches a newer commit on live readback and invalidates stale approval.
func TestP402_MissingFieldAutomaticReadbackAndUnconfirmedNeedsVerification(t *testing.T) {
	dataDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC))
	acp := &p212CountingACPFactory{}

	// Inject Dorothy owner env vars into host process to prove CLI sanitizer strips them!
	t.Setenv("DOROTHY_OWNER_TOKEN", "owner.super-secret-must-not-leak")
	t.Setenv("DOROTHY_TOKEN", "ipc.super-secret-must-not-leak")
	t.Setenv("DOROTHY_HOME", dataDir)

	eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
	defer func() { _ = eng.Close() }()
	owner := p212OwnerCaller()

	fixturePath := filepath.Join(dataDir, "gh_replay_fixture.json")
	writeCLIFixture := func(v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal cli fixture: %v", err)
		}
		if err := os.WriteFile(fixturePath, raw, 0o600); err != nil {
			t.Fatalf("write cli fixture: %v", err)
		}
	}

	// Register deterministic Windows-native CLI capability standing in for read-only `gh pr view`.
	cliCfg := NewGitHubReadOnlyCLIConfig(
		"gh-ro-cli",
		"proj-dorothy",
		coreHelperBin(t),
		[]string{"-test.run=^TestP402HelperProcess$", "--", "p402-gh-replay", fixturePath},
		"pr-view",
		nil,
		[]string{"headRefOid"},
	)
	cliCfg.Operations[0].RevisionField = "headRefOid"
	rawCfg, _ := json.Marshal(cliCfg)
	if _, err := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionAppRegister,
		Params: rawCfg,
	}); err != nil {
		t.Fatalf("register gh-ro-cli: %v", err)
	}

	// Canonical `gh pr view --json` output with both an old-commit review and current-commit review + statusCheckRollup.
	writeCLIFixture(map[string]any{
		"payload": map[string]any{
			"object_ref": "pr:klarkxy/dorothy#55",
			"repo":       "klarkxy/dorothy",
			"number":     55,
			"title":      "test CLI readback",
			"state":      "OPEN",
			"headRefOid": "sha-cli-v2",
			"url":        "https://github.com/klarkxy/dorothy/pull/55",
			"reviews": []any{
				map[string]any{"author": map[string]any{"login": "bob"}, "state": "APPROVED", "commit": map[string]any{"oid": "sha-cli-v1"}},
				map[string]any{"author": map[string]any{"login": "alice"}, "state": "APPROVED", "commit": map[string]any{"oid": "sha-cli-v2"}},
			},
			"statusCheckRollup": []any{
				map[string]any{"name": "ci/unit", "conclusion": "SUCCESS"},
				map[string]any{"name": "ci/vet", "conclusion": "SUCCESS"},
			},
		},
	})

	spec := model.PRTrackingSpec{
		Workspace:         "proj-dorothy",
		Recipient:         "master",
		Repo:              "klarkxy/dorothy",
		PRNumber:          55,
		InitialHeadSHA:    "sha-cli-v1",
		RequiredReviewers: []string{"alice"},
		RequiredChecks:    []string{"ci/unit", "ci/vet"},
		Connection:        "gh-ro-cli",
		Operation:         "pr-view",
		SimulatedReplay:   true,
	}

	// 1. One-shot query verifies CLI env sanitization & `gh pr view` parsing (bob's old approval excluded!).
	qRep, qErr := eng.QueryPRStatusViaReflex(context.Background(), owner, spec)
	if qErr != nil {
		t.Fatalf("QueryPRStatusViaReflex CLI: %v", qErr)
	}
	if !qRep.Ready || qRep.Snapshot.HeadSHA != "sha-cli-v2" || len(qRep.Snapshot.StaleReviews) != 1 || qRep.Snapshot.StaleReviews[0].Reviewer != "bob" {
		t.Fatalf("expected CLI snapshot parsed with bob's old review in StaleReviews: %+v", qRep.Snapshot)
	}
	capRes, _ := decodeCapabilityInvokeResult(qRep.UnifiedReflexRun.Steps[0].Data)
	if capRes.Structured["env_dorothy_owner"] != "" || capRes.Structured["env_dorothy_token"] != "" || capRes.Structured["env_dorothy_home"] != "" || capRes.Structured["env_dorothy_restricted"] != "1" {
		t.Fatalf("CLI child env leaked Dorothy credentials: %+v", capRes.Structured)
	}

	// 2. Create & enable rule starting on sha-cli-v1, then deliver event MISSING head_sha & review_state!
	_, rule, cErr := eng.CreatePRTrackingRule(owner, spec)
	if cErr != nil {
		t.Fatalf("CreatePRTrackingRule: %v", cErr)
	}
	if _, _, enErr := eng.EnablePRTrackingRule(owner, rule.ID, "enable cli test"); enErr != nil {
		t.Fatalf("EnablePRTrackingRule: %v", enErr)
	}

	clk.Advance(time.Second)
	outRB, rbErr := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
		EventID:       "ev-missing-fields",
		Kind:          "pr.review",
		Repo:          "klarkxy/dorothy",
		PRNumber:      55,
		MissingFields: []string{"head_sha", "review_state"},
	})
	if rbErr != nil {
		t.Fatalf("ProcessPRTrackingEvent missing fields: %v", rbErr)
	}
	if !outRB.ReadbackPerformed || outRB.CapabilityCalls < 1 || !outRB.NotificationSent || outRB.CurrentHeadSHA != "sha-cli-v2" {
		t.Fatalf("expected automatic readback to fill missing fields, advance SHA, and notify once: %+v", outRB)
	}

	// 3. Unconfirmed readback (missing expected field `headRefOid`) -> explicit `needs_verification`, NEVER pass!
	spec2 := spec
	spec2.PRNumber = 56
	spec2.InitialHeadSHA = "sha-56-v1"
	_, rule2, cErr2 := eng.CreatePRTrackingRule(owner, spec2)
	if cErr2 != nil {
		t.Fatalf("CreatePRTrackingRule 2: %v", cErr2)
	}
	_, _, _ = eng.EnablePRTrackingRule(owner, rule2.ID, "enable unconfirmed test")

	writeCLIFixture(map[string]any{
		"payload": map[string]any{
			"object_ref": "pr:klarkxy/dorothy#56",
			"repo":       "klarkxy/dorothy",
			"number":     56,
			// Intentionally omit `headRefOid` so capability classifies as CapabilityStateUnknown / missing_expected_fields!
			"state": "OPEN",
		},
	})
	clk.Advance(time.Second)
	outUnconf, unconfErr := eng.ProcessPRTrackingEvent(context.Background(), owner, rule2.ID, model.PRTrackingEvent{
		EventID:    "ev-unconf",
		Kind:       "pr.webhook",
		Repo:       "klarkxy/dorothy",
		PRNumber:   56,
		Incomplete: true,
	})
	if unconfErr != nil {
		t.Fatalf("ProcessPRTrackingEvent unconfirmed: %v", unconfErr)
	}
	if outUnconf.NotificationSent || outUnconf.Matched || outUnconf.Outcome != "needs_verification" || outUnconf.VerificationState != model.PRVerifyNeedsVerification {
		t.Fatalf("missing expected fields on readback must yield needs_verification (never pass): %+v", outUnconf)
	}

	// Empty JSON `{}` -> CapabilityStateEmpty -> also `needs_verification` (never pass!).
	writeCLIFixture(map[string]any{"raw_out": "{}"})
	clk.Advance(time.Second)
	outEmpty, emptyErr := eng.PollPRTrackingRule(context.Background(), owner, rule2.ID)
	if emptyErr != nil || outEmpty.NotificationSent || outEmpty.VerificationState != model.PRVerifyNeedsVerification {
		t.Fatalf("empty readback must yield needs_verification (never pass): out=%+v err=%v", outEmpty, emptyErr)
	}

	// 4. Verify-before-notify catches a race where live remote already advanced to a newer commit!
	spec3 := spec
	spec3.PRNumber = 57
	spec3.InitialHeadSHA = "sha-57-old"
	_, rule3, _ := eng.CreatePRTrackingRule(owner, spec3)
	_, _, _ = eng.EnablePRTrackingRule(owner, rule3.ID, "enable drift test")

	writeCLIFixture(map[string]any{
		"payload": map[string]any{
			"object_ref": "pr:klarkxy/dorothy#57",
			"repo":       "klarkxy/dorothy",
			"number":     57,
			"headRefOid": "sha-57-newer",
			"reviews":    []any{},
			"checks":     map[string]any{},
		},
	})
	clk.Advance(time.Second)
	outDrift, driftErr := eng.ProcessPRTrackingEvent(context.Background(), owner, rule3.ID, model.PRTrackingEvent{
		EventID:   "ev-race-old-sha",
		Kind:      "pr.snapshot",
		Repo:      "klarkxy/dorothy",
		PRNumber:  57,
		HeadSHA:   "sha-57-old",
		Approvals: map[string]string{"alice": "approved"},
		Checks:    map[string]string{"ci/unit": "passed", "ci/vet": "passed"},
	})
	if driftErr != nil || outDrift.NotificationSent || outDrift.CurrentHeadSHA != "sha-57-newer" {
		t.Fatalf("verify-before-notify must catch newer head_sha and refuse stale notification: out=%+v err=%v", outDrift, driftErr)
	}
	if acp.starts.Load() != 0 || acp.prompts.Load() != 0 {
		t.Fatalf("expected 0 model calls, got starts=%d prompts=%d", acp.starts.Load(), acp.prompts.Load())
	}
}

// TestP402_DisconnectBoundedBackoffAndRecovery verifies bounded exponential
// backoff on remote disconnection, zero calls during cooldown or after budget
// exhaustion, explicit `failed` state on exhaustion, and clean recovery on reconnect.
func TestP402_DisconnectBoundedBackoffAndRecovery(t *testing.T) {
	dataDir := t.TempDir()
	startTime := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	clk := newFakeClock(startTime)
	acp := &p212CountingACPFactory{}

	eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
	defer func() { _ = eng.Close() }()
	owner := p212OwnerCaller()

	fixture := newP402ReplayMCPFixture("gh-backoff-mcp")
	registerP402ReadOnlyMCP(t, eng, owner, "gh-backoff-mcp", "proj-dorothy", fixture)

	spec := model.PRTrackingSpec{
		Workspace:         "proj-dorothy",
		Recipient:         "master",
		Repo:              "klarkxy/dorothy",
		PRNumber:          60,
		InitialHeadSHA:    "sha-60",
		RequiredReviewers: []string{"alice"},
		RequiredChecks:    []string{"ci/test"},
		Connection:        "gh-backoff-mcp",
		Operation:         "pr-view",
		Backoff: model.PRBackoffPolicy{
			BaseDelayMS: 5000,
			Factor:      2.0,
			MaxDelayMS:  30000,
			MaxAttempts: 3,
		},
		SimulatedReplay: true,
	}
	_, rule, cErr := eng.CreatePRTrackingRule(owner, spec)
	if cErr != nil {
		t.Fatalf("CreatePRTrackingRule: %v", cErr)
	}
	_, _, _ = eng.EnablePRTrackingRule(owner, rule.ID, "enable backoff test")

	// Simulate MCP transport disconnect / tool failure.
	fixture.SetDisconnect("connection refused: github mcp offline")
	fixture.readCalls.Store(0)

	// Attempt 1 (via explicit disconnect event -> 5s backoff).
	clk.Advance(time.Second)
	t1 := clk.Now()
	out1, err1 := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
		EventID:            "ev-disc-1",
		Kind:               "pr.disconnected",
		Repo:               "klarkxy/dorothy",
		PRNumber:           60,
		RemoteDisconnected: true,
	})
	if err1 != nil || out1.Outcome != "backoff_waiting" || out1.BackoffAttempts != 1 || out1.NextRetryAt == nil {
		t.Fatalf("expected attempt 1 backoff_waiting, got out=%+v err=%v", out1, err1)
	}
	if !out1.NextRetryAt.Equal(t1.Add(5 * time.Second)) {
		t.Fatalf("expected 5s backoff delay, got %v (base %v)", out1.NextRetryAt.Sub(t1), t1)
	}

	// Poll BEFORE NextRetryAt -> ZERO capability calls!
	clk.Advance(2 * time.Second)
	outEarly, _ := eng.PollPRTrackingRule(context.Background(), owner, rule.ID)
	if outEarly.CapabilityCalls != 0 || fixture.readCalls.Load() != 0 || outEarly.Outcome != "backoff_waiting" {
		t.Fatalf("poll during backoff cooldown must make 0 capability calls: out=%+v calls=%d", outEarly, fixture.readCalls.Load())
	}

	// Advance past NextRetryAt -> Poll attempt 2 fails -> 10s exponential backoff!
	clk.Advance(4 * time.Second)
	t2 := clk.Now()
	out2, _ := eng.PollPRTrackingRule(context.Background(), owner, rule.ID)
	if out2.Outcome != "backoff_waiting" || out2.BackoffAttempts != 2 || out2.NextRetryAt == nil {
		t.Fatalf("expected attempt 2 backoff_waiting, got %+v", out2)
	}
	if !out2.NextRetryAt.Equal(t2.Add(10 * time.Second)) {
		t.Fatalf("expected 10s exponential backoff on attempt 2, got %v", out2.NextRetryAt.Sub(t2))
	}

	// Advance past NextRetryAt -> Poll attempt 3 exhausts budget (3/3) -> explicit `needs_verification` (transport_disconnected)!
	clk.Advance(11 * time.Second)
	out3, _ := eng.PollPRTrackingRule(context.Background(), owner, rule.ID)
	if out3.Outcome != "needs_verification" || out3.VerificationState != model.PRVerifyNeedsVerification || out3.BackoffAttempts != 3 || out3.NextRetryAt != nil {
		t.Fatalf("expected explicit needs_verification after transport disconnect backoff exhaustion (3/3), got %+v", out3)
	}
	if out3.BlockedReason == "" || out3.NextStep == "" {
		t.Fatalf("expected clear BlockedReason and NextStep on exhaustion: %+v", out3)
	}

	// Subsequent poll after budget exhaustion makes strictly ZERO capability calls!
	callsAtExhaust := fixture.readCalls.Load()
	clk.Advance(time.Minute)
	outAfterExhaust, _ := eng.PollPRTrackingRule(context.Background(), owner, rule.ID)
	if outAfterExhaust.CapabilityCalls != 0 || fixture.readCalls.Load() != callsAtExhaust {
		t.Fatalf("exhausted backoff must stop unbounded retries: out=%+v before=%d after=%d", outAfterExhaust, callsAtExhaust, fixture.readCalls.Load())
	}

	// --- Hard failure case: upstream tool error exhausts backoff into explicit `failed` ---
	specFail := spec
	specFail.PRNumber = 62
	specFail.InitialHeadSHA = "sha-62"
	specFail.Backoff.MaxAttempts = 2
	_, ruleFail, _ := eng.CreatePRTrackingRule(owner, specFail)
	_, _, _ = eng.EnablePRTrackingRule(owner, ruleFail.ID, "enable hard-failure backoff test")
	fixture.SetToolError("github api 503 upstream unavailable")
	clk.Advance(time.Second)
	outF1, _ := eng.PollPRTrackingRule(context.Background(), owner, ruleFail.ID)
	if outF1.Outcome != "backoff_waiting" || outF1.BackoffAttempts != 1 {
		t.Fatalf("expected attempt 1 backoff_waiting on hard failure, got %+v", outF1)
	}
	clk.Advance(6 * time.Second)
	outF2, _ := eng.PollPRTrackingRule(context.Background(), owner, ruleFail.ID)
	if outF2.Outcome != "failed" || outF2.VerificationState != model.PRVerifyFailed || outF2.BackoffAttempts != 2 || outF2.NextRetryAt != nil {
		t.Fatalf("expected explicit failed state after hard-failure backoff exhaustion (2/2), got %+v", outF2)
	}

	// --- Recovery case: reconnect before budget exhaustion resets backoff and notifies once ---
	fixture.SetDisconnect("connection refused: github mcp offline")
	specRec := spec
	specRec.PRNumber = 61
	specRec.InitialHeadSHA = "sha-61"
	_, ruleRec, _ := eng.CreatePRTrackingRule(owner, specRec)
	_, _, _ = eng.EnablePRTrackingRule(owner, ruleRec.ID, "enable recovery test")

	// Attempt 1 disconnect.
	clk.Advance(time.Second)
	outRec1, _ := eng.PollPRTrackingRule(context.Background(), owner, ruleRec.ID)
	if outRec1.Outcome != "backoff_waiting" || outRec1.BackoffAttempts != 1 {
		t.Fatalf("expected backoff_waiting on recovery rule attempt 1, got %+v", outRec1)
	}

	// Reconnect fixture with passing PR snapshot and advance clock past backoff window!
	fixture.SetPayload(map[string]any{
		"object_ref": "pr:klarkxy/dorothy#61",
		"repo":       "klarkxy/dorothy",
		"pr_number":  61,
		"head_sha":   "sha-61",
		"url":        "https://github.com/klarkxy/dorothy/pull/61",
		"approvals":  map[string]any{"alice": "approved"},
		"checks":     map[string]any{"ci/test": "passed"},
	})
	clk.Advance(6 * time.Second)
	outRec2, recErr2 := eng.PollPRTrackingRule(context.Background(), owner, ruleRec.ID)
	if recErr2 != nil || !outRec2.NotificationSent || outRec2.Outcome != "notified" {
		t.Fatalf("expected recovery poll after reconnect to notify once: out=%+v err=%v", outRec2, recErr2)
	}
	recStored, _, _ := eng.GetPRTrackingRecord(ruleRec.ID)
	if recStored.BackoffAttempts != 0 || recStored.NextRetryAt != nil {
		t.Fatalf("expected backoff counters reset after recovery, got %+v", recStored)
	}
	if acp.starts.Load() != 0 || acp.prompts.Load() != 0 {
		t.Fatalf("expected 0 model calls, got starts=%d prompts=%d", acp.starts.Load(), acp.prompts.Load())
	}
}

// TestP402_StrictReadOnlyNotifyOnlyPermissionBoundaryDeniesCommentPushMerge
// proves that a PR tracking / notification rule NEVER holds comment, push, merge,
// or write permissions at creation, grant validation, or runtime invocation.
func TestP402_StrictReadOnlyNotifyOnlyPermissionBoundaryDeniesCommentPushMerge(t *testing.T) {
	dataDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 20, 13, 0, 0, 0, time.UTC))
	acp := &p212CountingACPFactory{}

	eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
	defer func() { _ = eng.Close() }()
	owner := p212OwnerCaller()

	fixture := newP402ReplayMCPFixture("gh-boundary-mcp")
	fixture.Attach(eng)

	// Register an MCP connection exposing BOTH a read-only op and mutating write ops
	// (pr-comment, pr-merge, pr-push) so we can verify Dorothy strictly blocks them.
	cfg := model.CapabilityConnectionConfig{
		Name:      "gh-boundary-mcp",
		Kind:      model.CapabilityKindMCP,
		Ownership: model.OwnershipExternal,
		Workspace: "proj-dorothy",
		Transport: "in_memory",
		Readback:  model.ReadbackMCPNotify,
		Enabled:   true,
		Operations: []model.CapabilityOperationSpec{
			{Name: "pr-view", ToolName: "get_pr", Exposure: model.ExposureOnDemand, Mutating: false, RevisionField: "head_sha"},
			{Name: "pr-comment", ToolName: "comment_pr", Exposure: model.ExposureOnDemand, Mutating: true},
			{Name: "pr-merge", ToolName: "merge_pr", Exposure: model.ExposureOnDemand, Mutating: true},
			{Name: "pr-push", ToolName: "push_branch", Exposure: model.ExposureOnDemand, Mutating: true},
			// Even a mislabeled op with Mutating=false whose name/tool is a write verb MUST be rejected!
			{Name: "sneaky-merge", ToolName: "merge_pr", Exposure: model.ExposureOnDemand, Mutating: false},
		},
	}
	rawCfg, _ := json.Marshal(cfg)
	if _, err := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionAppRegister,
		Params: rawCfg,
	}); err != nil {
		t.Fatalf("register gh-boundary-mcp: %v", err)
	}
	_, _ = eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{Action: model.ActionAppProbe, TargetID: "gh-boundary-mcp"})

	baseSpec := model.PRTrackingSpec{
		Workspace:         "proj-dorothy",
		Recipient:         "master",
		Repo:              "klarkxy/dorothy",
		PRNumber:          70,
		InitialHeadSHA:    "sha-70",
		RequiredReviewers: []string{"alice"},
		RequiredChecks:    []string{"ci/test"},
		Connection:        "gh-boundary-mcp",
		Operation:         "pr-view",
		SimulatedReplay:   true,
	}

	// 1. Reject AllowWrite=true.
	badWrite := baseSpec
	badWrite.AllowWrite = true
	if _, _, err := eng.CreatePRTrackingRule(owner, badWrite); err == nil || err.Code != "pr_notify_only_violation" {
		t.Fatalf("expected pr_notify_only_violation for AllowWrite=true, got %v", err)
	}

	// 2. Reject requested comment / push / merge / mutating actions.
	for _, forbiddenAct := range []model.ActionName{"pr.comment", "pr.push", "pr.merge", model.ActionAppInvoke, model.ActionTaskComplete} {
		badAct := baseSpec
		badAct.RequestedExtraActions = []model.ActionName{forbiddenAct}
		if _, _, err := eng.CreatePRTrackingRule(owner, badAct); err == nil || err.Code != "pr_notify_only_violation" {
			t.Fatalf("expected pr_notify_only_violation for extra action %q, got %v", forbiddenAct, err)
		}
	}

	// 3. Reject binding to mutating or write-verb capability operations.
	for _, forbiddenOp := range []string{"pr-comment", "pr-merge", "pr-push", "sneaky-merge"} {
		badOp := baseSpec
		badOp.Operation = forbiddenOp
		if _, _, err := eng.CreatePRTrackingRule(owner, badOp); err == nil || err.Code != "pr_notify_only_violation" {
			t.Fatalf("expected pr_notify_only_violation for operation %q, got %v", forbiddenOp, err)
		}
	}

	// 3b. Reject mutating CLI subcommands/flags while allowing benign repo names like org/merge-tool!
	for _, badArgs := range [][]string{{"pr", "merge", "70"}, {"pr", "comment", "70"}, {"pr", "review", "--approve"}} {
		badCLI := baseSpec
		badCLI.CLIArgs = badArgs
		if _, _, err := eng.CreatePRTrackingRule(owner, badCLI); err == nil || err.Code != "pr_notify_only_violation" {
			t.Fatalf("expected pr_notify_only_violation for CLI args %v, got %v", badArgs, err)
		}
	}
	benignRepoSpec := baseSpec
	benignRepoSpec.CLIArgs = []string{"--repo", "acme/merge-tool", "--json", "headRefOid,reviews"}
	if _, _, err := eng.ValidatePRNotifyOnlyBoundary(benignRepoSpec); err != nil {
		t.Fatalf("benign --repo acme/merge-tool should not be falsely flagged: %v", err)
	}

	// 4. Reject binding to a pre-existing grant with AllowWrite=true.
	writeGrant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:          "broad write grant",
		Workspace:      "proj-dorothy",
		AllowedActions: []model.ActionName{model.ActionAppRefresh, model.ActionAppInvoke},
		AllowNotify:    true,
		AllowWrite:     true,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}
	badGrantSpec := baseSpec
	badGrantSpec.GrantID = writeGrant.ID
	if _, _, err := eng.CreatePRTrackingRule(owner, badGrantSpec); err == nil || err.Code != "pr_notify_only_violation" {
		t.Fatalf("expected pr_notify_only_violation for write grant, got %v", err)
	}

	// 5. Create valid read-only PR tracking rule & verify its minted runtime reflex identity
	//    CANNOT invoke pr-comment, pr-merge, or pr-push!
	rec, rule, cErr := eng.CreatePRTrackingRule(owner, baseSpec)
	if cErr != nil {
		t.Fatalf("CreatePRTrackingRule valid: %v", cErr)
	}
	if rec.PermissionBoundary.AllowWrite || rec.PermissionBoundary.AllowComment || rec.PermissionBoundary.AllowPush || rec.PermissionBoundary.AllowMerge || !rec.PermissionBoundary.ReadOnlyCapability {
		t.Fatalf("unexpected permission boundary: %+v", rec.PermissionBoundary)
	}
	grant, found, _ := eng.store.GetReflexGrant(rec.GrantID)
	if !found || grant.AllowWrite || !grant.AllowNotify || len(grant.AllowedActions) != 1 || grant.AllowedActions[0] != model.ActionAppRefresh {
		t.Fatalf("bound grant must be strictly read-only notify-only: %+v", grant)
	}

	scoped, issueErr := eng.auth.IssueReflexGrant(rule.ID, rule.Scope.Workspace, grant.AllowedActions, grant.AllowedTargets)
	if issueErr != nil {
		t.Fatalf("IssueReflexGrant: %v", issueErr)
	}
	defer eng.auth.RevokeScopedToken(scoped.Token)

	for _, writeOp := range []string{"gh-boundary-mcp/pr-comment", "gh-boundary-mcp/pr-merge", "gh-boundary-mcp/pr-push"} {
		if _, execErr := eng.ExecuteAction(context.Background(), scoped.Identity, model.ActionInvokeRequest{
			Action:   model.ActionAppInvoke,
			TargetID: writeOp,
		}); execErr == nil {
			t.Fatalf("PR notification rule identity must be denied %s", writeOp)
		}
		if _, refErr := eng.ExecuteAction(context.Background(), scoped.Identity, model.ActionInvokeRequest{
			Action:   model.ActionAppRefresh,
			TargetID: writeOp,
		}); refErr == nil {
			t.Fatalf("PR notification rule identity must be denied refreshing write op %s", writeOp)
		}
	}
	if fixture.writeCalls.Load() != 0 {
		t.Fatalf("expected ZERO write tool invocations on MCP server, got %d", fixture.writeCalls.Load())
	}
}

// TestP402_PauseAndRevokeGuaranteeZeroSubsequentCapabilityCallsAndNotifications
// verifies V4-02's strict zero-call guarantee after pausing or revoking a PR tracking rule.
func TestP402_PauseAndRevokeGuaranteeZeroSubsequentCapabilityCallsAndNotifications(t *testing.T) {
	dataDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC))
	acp := &p212CountingACPFactory{}

	eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
	defer func() { _ = eng.Close() }()
	owner := p212OwnerCaller()

	fixture := newP402ReplayMCPFixture("gh-pause-mcp")
	registerP402ReadOnlyMCP(t, eng, owner, "gh-pause-mcp", "proj-dorothy", fixture)
	fixture.SetPayload(map[string]any{
		"object_ref": "pr:klarkxy/dorothy#80",
		"repo":       "klarkxy/dorothy",
		"pr_number":  80,
		"head_sha":   "sha-80",
		"url":        "https://github.com/klarkxy/dorothy/pull/80",
		"approvals":  map[string]any{"alice": "approved"},
		"checks":     map[string]any{"ci/test": "passed"},
	})

	rec, rule, cErr := eng.CreatePRTrackingRule(owner, model.PRTrackingSpec{
		Workspace:         "proj-dorothy",
		Recipient:         "master",
		Repo:              "klarkxy/dorothy",
		PRNumber:          80,
		InitialHeadSHA:    "sha-80",
		RequiredReviewers: []string{"alice"},
		RequiredChecks:    []string{"ci/test"},
		Connection:        "gh-pause-mcp",
		Operation:         "pr-view",
		SimulatedReplay:   true,
	})
	if cErr != nil {
		t.Fatalf("CreatePRTrackingRule: %v", cErr)
	}
	_, _, _ = eng.EnablePRTrackingRule(owner, rule.ID, "enable pause/revoke test")

	wtResp, wtErr := eng.AttachPRTrackingWaitTicket(context.Background(), owner, rule.ID, model.WaitTicketRegisterRequest{
		SegmentID: eng.currentSegmentID(),
		BranchRef: "main",
	}, nil)
	if wtErr != nil {
		t.Fatalf("AttachPRTrackingWaitTicket: %v", wtErr)
	}

	// 1. PAUSE rule -> zero subsequent capability calls or notifications!
	pausedRec, pausedRule, pErr := eng.PausePRTrackingRule(owner, rule.ID, "owner paused PR watch")
	if pErr != nil || pausedRule.Status != model.ReflexRulePaused || pausedRec.VerificationState != model.PRVerifyPaused {
		t.Fatalf("PausePRTrackingRule: rec=%+v rule=%+v err=%v", pausedRec, pausedRule, pErr)
	}
	fixture.readCalls.Store(0)
	clk.Advance(time.Second)

	outMissing, _ := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
		EventID: "ev-paused-missing", Kind: "pr.webhook", Repo: "klarkxy/dorothy", PRNumber: 80, Incomplete: true,
	})
	outPassing, _ := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
		EventID: "ev-paused-pass", Kind: "pr.snapshot", Repo: "klarkxy/dorothy", PRNumber: 80, HeadSHA: "sha-80",
		Approvals: map[string]string{"alice": "approved"}, Checks: map[string]string{"ci/test": "passed"},
	})
	outPoll, _ := eng.PollPRTrackingRule(context.Background(), owner, rule.ID)

	for _, o := range []model.PRTrackingEventOutcome{outMissing, outPassing, outPoll} {
		if o.Outcome != "rule_inactive" || o.CapabilityCalls != 0 || o.NotificationSent {
			t.Fatalf("paused rule must produce 0 calls and 0 notifications: %+v", o)
		}
	}
	if fixture.readCalls.Load() != 0 {
		t.Fatalf("paused rule invoked external capability %d times (expected 0)", fixture.readCalls.Load())
	}

	// 2. RESUME, then REVOKE rule -> cancels WaitTicket and guarantees ZERO calls forever!
	if _, _, rErr := eng.ResumePRTrackingRule(owner, rule.ID, "brief resume"); rErr != nil {
		t.Fatalf("ResumePRTrackingRule: %v", rErr)
	}
	revRec, revRule, rvErr := eng.RevokePRTrackingRule(owner, rule.ID, "owner revoked PR watch")
	if rvErr != nil || revRule.Status != model.ReflexRuleRevoked || revRec.VerificationState != model.PRVerifyRevoked {
		t.Fatalf("RevokePRTrackingRule: rec=%+v rule=%+v err=%v", revRec, revRule, rvErr)
	}

	// Verify attached P3-03 WaitTicket was cancelled on revoke.
	wtAfter, wtFound, _ := eng.GetWaitTicket(wtResp.Ticket.TicketID)
	if !wtFound || wtAfter.Status != model.WaitTicketStatusCancelled {
		t.Fatalf("expected attached WaitTicket cancelled on rule revoke, got found=%v status=%s", wtFound, wtAfter.Status)
	}

	fixture.readCalls.Store(0)
	clk.Advance(time.Second)
	outRevEv, _ := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
		EventID: "ev-revoked-missing", Kind: "pr.webhook", Repo: "klarkxy/dorothy", PRNumber: 80, Incomplete: true,
	})
	outRevPass, _ := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
		EventID: "ev-revoked-pass", Kind: "pr.snapshot", Repo: "klarkxy/dorothy", PRNumber: 80, HeadSHA: "sha-80",
		Approvals: map[string]string{"alice": "approved"}, Checks: map[string]string{"ci/test": "passed"},
	})
	outRevPoll, _ := eng.PollPRTrackingRule(context.Background(), owner, rule.ID)

	for _, o := range []model.PRTrackingEventOutcome{outRevEv, outRevPass, outRevPoll} {
		if o.Outcome != "rule_inactive" || o.CapabilityCalls != 0 || o.NotificationSent {
			t.Fatalf("revoked rule must produce 0 calls and 0 notifications: %+v", o)
		}
	}
	if fixture.readCalls.Load() != 0 {
		t.Fatalf("revoked rule invoked external capability %d times (expected 0)", fixture.readCalls.Load())
	}
	if _, _, reEnErr := eng.EnablePRTrackingRule(owner, rec.RuleID, "try re-enable"); reEnErr == nil || reEnErr.Code != "rule_revoked" {
		t.Fatalf("expected rule_revoked on re-enable attempt, got %v", reEnErr)
	}
	if msgs, _ := eng.history.Recent(20); len(msgs) != 0 {
		t.Fatalf("expected 0 history notifications across pause/revoke, got %d", len(msgs))
	}
	if acp.starts.Load() != 0 || acp.prompts.Load() != 0 {
		t.Fatalf("expected 0 model calls, got starts=%d prompts=%d", acp.starts.Load(), acp.prompts.Load())
	}
}

// TestP402_AmbiguousCommentDeferralToDotPendingWhenModelFreeAndIsolation verifies:
//  1. Ambiguous free-text comments ("大致可以") keep PR readiness UNMET.
//  2. Untrusted comment body is wrapped in D41 <external-content-... trust="untrusted"> fencing.
//  3. When all models are disconnected, deferral creates a durable ReflexPendingJudgment
//     (`pending_model`) with 0 model calls and preserves direct evidence link.
//  4. Other deterministic PR rules continue executing unblocked.
func TestP402_AmbiguousCommentDeferralToDotPendingWhenModelFreeAndIsolation(t *testing.T) {
	dataDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC))
	acp := &p212CountingACPFactory{}

	eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
	defer func() { _ = eng.Close() }()
	owner := p212OwnerCaller()

	fixture := newP402ReplayMCPFixture("gh-ambig-mcp")
	registerP402ReadOnlyMCP(t, eng, owner, "gh-ambig-mcp", "proj-dorothy", fixture)

	// Rule A: PR #90 receives an ambiguous comment.
	_, ruleA, cErr := eng.CreatePRTrackingRule(owner, model.PRTrackingSpec{
		Workspace:         "proj-dorothy",
		Recipient:         "master",
		Repo:              "klarkxy/dorothy",
		PRNumber:          90,
		InitialHeadSHA:    "sha-90",
		RequiredReviewers: []string{"alice"},
		RequiredChecks:    []string{"ci/test"},
		Connection:        "gh-ambig-mcp",
		Operation:         "pr-view",
		SimulatedReplay:   true,
	})
	if cErr != nil {
		t.Fatalf("CreatePRTrackingRule A: %v", cErr)
	}
	_, _, _ = eng.EnablePRTrackingRule(owner, ruleA.ID, "enable A")

	wtResp, wtErr := eng.AttachPRTrackingWaitTicket(context.Background(), owner, ruleA.ID, model.WaitTicketRegisterRequest{
		SegmentID: eng.currentSegmentID(),
		BranchRef: "main",
		Condition: model.WaitWakeupCondition{
			Kind:           model.WaitTargetExternalCheck,
			ExpectedStatus: "approved",
		},
	}, nil)
	if wtErr != nil {
		t.Fatalf("AttachPRTrackingWaitTicket A: %v", wtErr)
	}

	// Rule B: independent PR #91 should proceed normally without being blocked by Rule A.
	_, ruleB, cErrB := eng.CreatePRTrackingRule(owner, model.PRTrackingSpec{
		Workspace:         "proj-dorothy",
		Recipient:         "master",
		Repo:              "klarkxy/dorothy",
		PRNumber:          91,
		InitialHeadSHA:    "sha-91",
		RequiredReviewers: []string{"bob"},
		RequiredChecks:    []string{"ci/test"},
		Connection:        "gh-ambig-mcp",
		Operation:         "pr-view",
		SimulatedReplay:   true,
	})
	if cErrB != nil {
		t.Fatalf("CreatePRTrackingRule B: %v", cErrB)
	}
	_, _, _ = eng.EnablePRTrackingRule(owner, ruleB.ID, "enable B")

	// Send ambiguous comment on PR #90 ("大致可以，但边界再确认下").
	clk.Advance(time.Second)
	outAmbig, ambErr := eng.ProcessPRTrackingEvent(context.Background(), owner, ruleA.ID, model.PRTrackingEvent{
		EventID:     "ev-ambig-90",
		Kind:        "pr.comment",
		Repo:        "klarkxy/dorothy",
		PRNumber:    90,
		HeadSHA:     "sha-90",
		Reviewer:    "alice",
		ReviewState: "commented",
		Comment:     "大致可以，但边界再确认下",
		Ambiguous:   true,
	})
	if ambErr != nil {
		t.Fatalf("ProcessPRTrackingEvent ambiguous: %v", ambErr)
	}
	if outAmbig.NotificationSent || outAmbig.Matched || outAmbig.Outcome != "needs_model" || outAmbig.VerificationState != model.PRVerifyNeedsModel {
		t.Fatalf("ambiguous comment must stay unmet and defer to Dot: %+v", outAmbig)
	}
	if outAmbig.PendingJudgmentID == "" || !strings.Contains(outAmbig.DirectEvidenceURL, "klarkxy/dorothy/pull/90/commits/sha-90") {
		t.Fatalf("expected PendingJudgmentID & DirectEvidenceURL, got %+v", outAmbig)
	}

	judgments, jErr := eng.ListReflexPendingJudgments(owner, ruleA.ID)
	if jErr != nil || len(judgments) != 1 || judgments[0].Status != model.ReflexJudgmentPendingModel {
		t.Fatalf("expected 1 durable pending_model judgment, got %+v (err=%v)", judgments, jErr)
	}
	if !strings.Contains(judgments[0].AmbiguousContent, `trust="untrusted"`) || !strings.Contains(judgments[0].AmbiguousContent, "大致可以") {
		t.Fatalf("expected D41 untrusted fencing around ambiguous comment, got %q", judgments[0].AmbiguousContent)
	}

	// Verify attached P3-03 WaitTicket was NOT falsely fulfilled by ambiguous comment!
	wtA, _, _ := eng.GetWaitTicket(wtResp.Ticket.TicketID)
	if wtA.Status == model.WaitTicketStatusFulfilled {
		t.Fatalf("ambiguous comment must NOT fulfill attached WaitTicket: %+v", wtA)
	}

	// Verify Rule B (PR #91) is completely unblocked and notifies deterministically with 0 model calls!
	fixture.SetPayload(map[string]any{
		"object_ref": "pr:klarkxy/dorothy#91",
		"repo":       "klarkxy/dorothy",
		"pr_number":  91,
		"head_sha":   "sha-91",
		"url":        "https://github.com/klarkxy/dorothy/pull/91",
		"approvals":  map[string]any{"bob": "approved"},
		"checks":     map[string]any{"ci/test": "passed"},
	})
	clk.Advance(time.Second)
	outB, errB := eng.ProcessPRTrackingEvent(context.Background(), owner, ruleB.ID, model.PRTrackingEvent{
		EventID:   "ev-ready-91",
		Kind:      "pr.snapshot",
		Repo:      "klarkxy/dorothy",
		PRNumber:  91,
		HeadSHA:   "sha-91",
		Approvals: map[string]string{"bob": "approved"},
		Checks:    map[string]string{"ci/test": "passed"},
	})
	if errB != nil || !outB.NotificationSent || outB.Outcome != "notified" {
		t.Fatalf("independent deterministic PR rule B must not be blocked: out=%+v err=%v", outB, errB)
	}

	if acp.starts.Load() != 0 || acp.prompts.Load() != 0 {
		t.Fatalf("expected 0 model calls, got starts=%d prompts=%d", acp.starts.Load(), acp.prompts.Load())
	}
}

// TestP402_D158RealVsMockBoundaryExplicitlyRecorded verifies that D158's real vs
// simulated verification boundary (`待实测`) persists cleanly across Core restarts.
func TestP402_D158RealVsMockBoundaryExplicitlyRecorded(t *testing.T) {
	dataDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC))
	acp := &p212CountingACPFactory{}

	eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
	owner := p212OwnerCaller()

	fixture := newP402ReplayMCPFixture("gh-d158-mcp")
	registerP402ReadOnlyMCP(t, eng, owner, "gh-d158-mcp", "proj-dorothy", fixture)
	fixture.SetPayload(map[string]any{
		"object_ref": "pr:klarkxy/dorothy#158",
		"repo":       "klarkxy/dorothy",
		"pr_number":  158,
		"head_sha":   "sha-158",
		"url":        "https://github.com/klarkxy/dorothy/pull/158",
	})

	spec := model.PRTrackingSpec{
		Workspace:         "proj-dorothy",
		Recipient:         "master",
		Repo:              "klarkxy/dorothy",
		PRNumber:          158,
		InitialHeadSHA:    "sha-158",
		RequiredReviewers: []string{"alice"},
		RequiredChecks:    []string{"ci/test"},
		Connection:        "gh-d158-mcp",
		Operation:         "pr-view",
		SimulatedReplay:   true,
	}

	rec, rule, cErr := eng.CreatePRTrackingRule(owner, spec)
	if cErr != nil {
		t.Fatalf("CreatePRTrackingRule: %v", cErr)
	}
	if rec.VerificationBoundary.LiveReadOnlyQuery != model.PRRealTestPending ||
		!rec.VerificationBoundary.SimulatedReplayUsed ||
		!rec.VerificationBoundary.ExternalLoginManagedByTool ||
		!strings.Contains(rec.VerificationBoundary.RealRequestBoundary, "待实测") {
		t.Fatalf("expected explicit D158 boundary metadata on creation: %+v", rec.VerificationBoundary)
	}

	// Restart Core and confirm PRTrackingRecord + D158 boundary survive intact in bbolt.
	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	eng2 := newP402ModelFreeEngine(t, dataDir, clk, acp)
	defer func() { _ = eng2.Close() }()

	reloaded, found, err := eng2.GetPRTrackingRecord(rule.ID)
	if err != nil || !found {
		t.Fatalf("GetPRTrackingRecord after restart: found=%v err=%v", found, err)
	}
	if reloaded.VerificationBoundary.LiveReadOnlyQuery != model.PRRealTestPending ||
		!reloaded.VerificationBoundary.SimulatedReplayUsed ||
		!reloaded.VerificationBoundary.ExternalLoginManagedByTool ||
		reloaded.PermissionBoundary.AllowMerge ||
		reloaded.PermissionBoundary.AllowComment ||
		reloaded.PermissionBoundary.AllowPush {
		t.Fatalf("reloaded D158/permission boundary mismatch: %+v", reloaded)
	}
}

// TestP402_ReviewRegressions_GeminiApp verifies all fixes for PR #79 Gemini App review:
//  1. CamelCase and concatenated lowercase write verbs (mergePullRequest, addComment,
//     pushBranch, createReview, mergepullrequest, addcomment, ...) are blocked.
//  2. `gh api` write requests (`-X POST`, `--method=PUT`, `repos/.../comments`) and
//     short mutating flags (`-a`, `-b`, `-F`, `-m`, `-s`, `-d`, `-c`) are blocked,
//     while benign `--repo acme/merge-tool` / `-R acme/merge-tool` read-only queries pass.
//  3. `ProcessPRTrackingEvent` strictly respects `backoff_waiting` cooldown windows
//     (0 capability calls on missing-field & verify-before-notify events before NextRetryAt).
//  4. `CreatePRTrackingRule` rolls back rule, dedicated grant, and attached WaitTicket
//     when `savePRTrackingRecord` fails; lifecycle/event save errors propagate cleanly.
//  5. `applyConfirmedPRSnapshot` syncs structured `Approvals`/`Checks` (and populates
//     `ChecksDetailed`) before escalating unapproved `AmbiguousComments` to Dot.
func TestP402_ReviewRegressions_GeminiApp(t *testing.T) {
	t.Run("CamelCaseAndConcatWriteVerbsBlocked", func(t *testing.T) {
		dataDir := t.TempDir()
		clk := newFakeClock(time.Date(2026, 12, 20, 17, 0, 0, 0, time.UTC))
		acp := &p212CountingACPFactory{}
		eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
		defer func() { _ = eng.Close() }()
		owner := p212OwnerCaller()

		fixture := newP402ReplayMCPFixture("gh-camel-mcp")
		fixture.Attach(eng)
		cfg := model.CapabilityConnectionConfig{
			Name:      "gh-camel-mcp",
			Kind:      model.CapabilityKindMCP,
			Ownership: model.OwnershipExternal,
			Workspace: "proj-dorothy",
			Transport: "in_memory",
			Readback:  model.ReadbackMCPNotify,
			Enabled:   true,
			Operations: []model.CapabilityOperationSpec{
				{Name: "getPullRequest", ToolName: "getPullRequest", Exposure: model.ExposureOnDemand, Mutating: false, RevisionField: "head_sha"},
				{Name: "mergePullRequest", ToolName: "get_pr", Exposure: model.ExposureOnDemand, Mutating: false},
				{Name: "addComment", ToolName: "get_pr", Exposure: model.ExposureOnDemand, Mutating: false},
				{Name: "pushBranch", ToolName: "get_pr", Exposure: model.ExposureOnDemand, Mutating: false},
				{Name: "createReview", ToolName: "get_pr", Exposure: model.ExposureOnDemand, Mutating: false},
				{Name: "closepullrequest", ToolName: "get_pr", Exposure: model.ExposureOnDemand, Mutating: false},
				{Name: "submitreview", ToolName: "get_pr", Exposure: model.ExposureOnDemand, Mutating: false},
				{Name: "safe-alias-1", ToolName: "mergePullRequest", Exposure: model.ExposureOnDemand, Mutating: false},
				{Name: "safe-alias-2", ToolName: "addComment", Exposure: model.ExposureOnDemand, Mutating: false},
				{Name: "safe-alias-3", ToolName: "pushBranch", Exposure: model.ExposureOnDemand, Mutating: false},
				{Name: "safe-alias-4", ToolName: "createReview", Exposure: model.ExposureOnDemand, Mutating: false},
			},
		}
		rawCfg, _ := json.Marshal(cfg)
		if _, err := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
			Action: model.ActionAppRegister,
			Params: rawCfg,
		}); err != nil {
			t.Fatalf("register gh-camel-mcp: %v", err)
		}

		base := model.PRTrackingSpec{
			Workspace:       "proj-dorothy",
			Recipient:       "master",
			Repo:            "klarkxy/dorothy",
			PRNumber:        101,
			Connection:      "gh-camel-mcp",
			Operation:       "getPullRequest",
			SimulatedReplay: true,
		}
		if _, _, err := eng.ValidatePRNotifyOnlyBoundary(base); err != nil {
			t.Fatalf("read-only camelCase op getPullRequest should be allowed, got %v", err)
		}

		for _, opName := range []string{
			"mergePullRequest", "addComment", "pushBranch", "createReview",
			"closepullrequest", "submitreview",
			"safe-alias-1", "safe-alias-2", "safe-alias-3", "safe-alias-4",
		} {
			bad := base
			bad.Operation = opName
			if _, _, err := eng.ValidatePRNotifyOnlyBoundary(bad); err == nil || err.Code != "pr_notify_only_violation" {
				t.Fatalf("expected pr_notify_only_violation for camelCase/concat op %q, got %v", opName, err)
			}
		}
	})

	t.Run("GHAPIAndShortWriteFlagsBlocked", func(t *testing.T) {
		dataDir := t.TempDir()
		clk := newFakeClock(time.Date(2026, 12, 20, 17, 10, 0, 0, time.UTC))
		acp := &p212CountingACPFactory{}
		eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
		defer func() { _ = eng.Close() }()
		owner := p212OwnerCaller()

		fixture := newP402ReplayMCPFixture("gh-cli-args-mcp")
		registerP402ReadOnlyMCP(t, eng, owner, "gh-cli-args-mcp", "proj-dorothy", fixture)

		base := model.PRTrackingSpec{
			Workspace:       "proj-dorothy",
			Recipient:       "master",
			Repo:            "klarkxy/dorothy",
			PRNumber:        102,
			Connection:      "gh-cli-args-mcp",
			Operation:       "pr-view",
			SimulatedReplay: true,
		}

		allowedArgSets := [][]string{
			{"pr", "view", "102", "--repo", "acme/merge-tool", "--json", "headRefOid,reviews,statusCheckRollup"},
			{"pr", "view", "102", "-R", "acme/merge-tool", "--jq", ".headRefOid"},
			{"pr", "view", "102", "--repo=acme/merge-tool", "-t", "{{.headRefOid}}"},
		}
		for _, args := range allowedArgSets {
			okSpec := base
			okSpec.CLIArgs = args
			if _, _, err := eng.ValidatePRNotifyOnlyBoundary(okSpec); err != nil {
				t.Fatalf("expected read-only args %v to pass, got %v", args, err)
			}
		}

		blockedArgSets := [][]string{
			{"api", "-X", "POST", "repos/owner/repo/issues/33/comments"},
			{"api", "--method=PUT", "repos/owner/repo/pulls/33/merge"},
			{"repos/owner/repo/pulls/33/merge"},
			{"pr", "view", "102", "-a"},
			{"pr", "view", "102", "-b", "LGTM"},
			{"pr", "view", "102", "-F", "body.txt"},
			{"pr", "view", "102", "-m"},
			{"pr", "view", "102", "-s"},
			{"pr", "view", "102", "-d"},
			{"pr", "view", "102", "-c"},
			{"pr", "view", "102", "-X", "POST"},
			{"pr", "review", "102"},
			{"pr", "view", "--repo", "repos/owner/repo/pulls/33/merge"},
		}
		for _, args := range blockedArgSets {
			bad := base
			bad.CLIArgs = args
			if _, _, err := eng.ValidatePRNotifyOnlyBoundary(bad); err == nil || err.Code != "pr_notify_only_violation" {
				t.Fatalf("expected pr_notify_only_violation for CLI args %v, got %v", args, err)
			}
		}
	})

	t.Run("ProcessPRTrackingEventRespectsBackoffCooldown", func(t *testing.T) {
		dataDir := t.TempDir()
		startTime := time.Date(2026, 12, 20, 17, 20, 0, 0, time.UTC)
		clk := newFakeClock(startTime)
		acp := &p212CountingACPFactory{}
		eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
		defer func() { _ = eng.Close() }()
		owner := p212OwnerCaller()

		fixture := newP402ReplayMCPFixture("gh-cooldown-mcp")
		registerP402ReadOnlyMCP(t, eng, owner, "gh-cooldown-mcp", "proj-dorothy", fixture)
		fixture.SetDisconnect("connection refused: offline")

		_, rule, cErr := eng.CreatePRTrackingRule(owner, model.PRTrackingSpec{
			Workspace:         "proj-dorothy",
			Recipient:         "master",
			Repo:              "klarkxy/dorothy",
			PRNumber:          103,
			InitialHeadSHA:    "sha-103",
			RequiredReviewers: []string{"alice"},
			RequiredChecks:    []string{"ci/test"},
			Connection:        "gh-cooldown-mcp",
			Operation:         "pr-view",
			Backoff:           model.PRBackoffPolicy{BaseDelayMS: 10000, Factor: 2.0, MaxDelayMS: 60000, MaxAttempts: 3},
			SimulatedReplay:   true,
		})
		if cErr != nil {
			t.Fatalf("CreatePRTrackingRule: %v", cErr)
		}
		_, _, _ = eng.EnablePRTrackingRule(owner, rule.ID, "enable cooldown test")

		// Trigger disconnect -> enters 10s backoff cooldown.
		clk.Advance(time.Second)
		outDisc, errDisc := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
			EventID: "ev-cd-disc", Kind: "pr.disconnected", Repo: "klarkxy/dorothy", PRNumber: 103, RemoteDisconnected: true,
		})
		if errDisc != nil || outDisc.Outcome != "backoff_waiting" || outDisc.NextRetryAt == nil {
			t.Fatalf("expected backoff_waiting after disconnect, got out=%+v err=%v", outDisc, errDisc)
		}

		// During cooldown (+3s < 10s), missing-field AND verify-before-notify events MUST make ZERO capability calls!
		fixture.readCalls.Store(0)
		clk.Advance(3 * time.Second)
		outMissing, errMissing := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
			EventID: "ev-cd-missing", Kind: "pr.webhook", Repo: "klarkxy/dorothy", PRNumber: 103, Incomplete: true,
		})
		if errMissing != nil || outMissing.Outcome != "backoff_waiting" || outMissing.CapabilityCalls != 0 {
			t.Fatalf("missing-field event during cooldown must not call capability: out=%+v err=%v", outMissing, errMissing)
		}
		outMatch, errMatch := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
			EventID: "ev-cd-match", Kind: "pr.snapshot", Repo: "klarkxy/dorothy", PRNumber: 103, HeadSHA: "sha-103",
			Approvals: map[string]string{"alice": "approved"}, Checks: map[string]string{"ci/test": "passed"},
		})
		if errMatch != nil || outMatch.Outcome != "backoff_waiting" || outMatch.CapabilityCalls != 0 || outMatch.NotificationSent {
			t.Fatalf("verify-before-notify event during cooldown must not call capability or notify: out=%+v err=%v", outMatch, errMatch)
		}
		if fixture.readCalls.Load() != 0 {
			t.Fatalf("expected strictly 0 capability calls during cooldown, got %d", fixture.readCalls.Load())
		}

		// After cooldown elapses and remote reconnects, event readback proceeds and notifies once!
		fixture.SetPayload(map[string]any{
			"object_ref": "pr:klarkxy/dorothy#103",
			"repo":       "klarkxy/dorothy",
			"pr_number":  103,
			"head_sha":   "sha-103",
			"url":        "https://github.com/klarkxy/dorothy/pull/103",
			"approvals":  map[string]any{"alice": "approved"},
			"checks":     map[string]any{"ci/test": "passed"},
		})
		clk.Advance(8 * time.Second)
		outAfter, errAfter := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
			EventID: "ev-cd-after", Kind: "pr.webhook", Repo: "klarkxy/dorothy", PRNumber: 103, Incomplete: true,
		})
		if errAfter != nil || !outAfter.NotificationSent || outAfter.Outcome != "notified" {
			t.Fatalf("expected recovery after cooldown elapsed, got out=%+v err=%v", outAfter, errAfter)
		}
	})

	t.Run("CreateAndLifecyclePersistenceFailureRollbackAndErrorPropagation", func(t *testing.T) {
		dataDir := t.TempDir()
		clk := newFakeClock(time.Date(2026, 12, 20, 17, 30, 0, 0, time.UTC))
		acp := &p212CountingACPFactory{}
		eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
		defer func() { _ = eng.Close() }()
		owner := p212OwnerCaller()

		fixture := newP402ReplayMCPFixture("gh-rollback-mcp")
		registerP402ReadOnlyMCP(t, eng, owner, "gh-rollback-mcp", "proj-dorothy", fixture)

		// Inject save failure on CreatePRTrackingRule (with attached WaitTicket).
		prTrackingSaveHookMu.Lock()
		prTrackingSaveHook = func(_ *storage.Store, _ string, _ model.PRTrackingRecord) error {
			return errors.New("injected bbolt write failure")
		}
		prTrackingSaveHookMu.Unlock()
		t.Cleanup(func() {
			prTrackingSaveHookMu.Lock()
			prTrackingSaveHook = nil
			prTrackingSaveHookMu.Unlock()
		})

		_, _, cErr := eng.CreatePRTrackingRule(owner, model.PRTrackingSpec{
			Workspace:         "proj-dorothy",
			Recipient:         "master",
			Repo:              "klarkxy/dorothy",
			PRNumber:          104,
			InitialHeadSHA:    "sha-104",
			RequiredReviewers: []string{"alice"},
			RequiredChecks:    []string{"ci/test"},
			Connection:        "gh-rollback-mcp",
			Operation:         "pr-view",
			SimulatedReplay:   true,
			AttachWaitTicket: &model.WaitTicketRegisterRequest{
				SegmentID: eng.currentSegmentID(),
				BranchRef: "main",
			},
		})
		if cErr == nil || cErr.Code != "storage_error" {
			t.Fatalf("expected storage_error on save failure, got %v", cErr)
		}

		// Verify compensating rollback: rule revoked, grant revoked, WaitTicket cancelled!
		rules, _ := eng.ListReflexRules(owner, true)
		if len(rules) != 1 || rules[0].Status != model.ReflexRuleRevoked {
			t.Fatalf("expected orphaned rule rolled back to revoked, got %+v", rules)
		}
		grants, _ := eng.ListReflexGrants(owner)
		if len(grants) != 1 || grants[0].Status != model.ReflexGrantRevoked {
			t.Fatalf("expected dedicated grant rolled back to revoked, got %+v", grants)
		}
		tickets, _ := eng.ListWaitTickets(model.WaitTicketFilter{})
		if len(tickets) != 1 || tickets[0].Status != model.WaitTicketStatusCancelled {
			t.Fatalf("expected attached WaitTicket rolled back to cancelled, got %+v", tickets)
		}

		// Clear hook, create & enable valid rule, then verify Pause propagates save error cleanly!
		prTrackingSaveHookMu.Lock()
		prTrackingSaveHook = nil
		prTrackingSaveHookMu.Unlock()

		_, okRule, okErr := eng.CreatePRTrackingRule(owner, model.PRTrackingSpec{
			Workspace:         "proj-dorothy",
			Recipient:         "master",
			Repo:              "klarkxy/dorothy",
			PRNumber:          105,
			InitialHeadSHA:    "sha-105",
			RequiredReviewers: []string{"alice"},
			RequiredChecks:    []string{"ci/test"},
			Connection:        "gh-rollback-mcp",
			Operation:         "pr-view",
			SimulatedReplay:   true,
		})
		if okErr != nil {
			t.Fatalf("CreatePRTrackingRule valid: %v", okErr)
		}
		_, _, _ = eng.EnablePRTrackingRule(owner, okRule.ID, "enable")

		prTrackingSaveHookMu.Lock()
		prTrackingSaveHook = func(_ *storage.Store, _ string, _ model.PRTrackingRecord) error {
			return errors.New("injected pause save failure")
		}
		prTrackingSaveHookMu.Unlock()

		if _, _, pErr := eng.PausePRTrackingRule(owner, okRule.ID, "pause"); pErr == nil || pErr.Code != "storage_error" {
			t.Fatalf("expected storage_error propagated from PausePRTrackingRule, got %v", pErr)
		}
	})

	t.Run("AmbiguousSnapshotSyncsOtherApprovalsAndChecksBeforeDeferral", func(t *testing.T) {
		dataDir := t.TempDir()
		clk := newFakeClock(time.Date(2026, 12, 20, 17, 40, 0, 0, time.UTC))
		acp := &p212CountingACPFactory{}
		eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
		defer func() { _ = eng.Close() }()
		owner := p212OwnerCaller()

		fixture := newP402ReplayMCPFixture("gh-sync-ambig-mcp")
		registerP402ReadOnlyMCP(t, eng, owner, "gh-sync-ambig-mcp", "proj-dorothy", fixture)
		fixture.SetPayload(map[string]any{
			"object_ref": "pr:klarkxy/dorothy#106",
			"repo":       "klarkxy/dorothy",
			"pr_number":  106,
			"head_sha":   "sha-106",
			"url":        "https://github.com/klarkxy/dorothy/pull/106",
			"reviews": []any{
				map[string]any{"reviewer": "bob", "state": "APPROVED", "commit_sha": "sha-106"},
				map[string]any{"reviewer": "alice", "state": "COMMENTED", "commit_sha": "sha-106", "body": "大致可以，再看一眼"},
			},
			"statusCheckRollup": []any{
				map[string]any{"name": "ci/test", "conclusion": "SUCCESS", "detailsUrl": "https://github.com/klarkxy/dorothy/runs/1"},
				map[string]any{"name": "ci/vet", "conclusion": "SUCCESS", "detailsUrl": "https://github.com/klarkxy/dorothy/runs/2"},
			},
		})

		spec := model.PRTrackingSpec{
			Workspace:         "proj-dorothy",
			Recipient:         "master",
			Repo:              "klarkxy/dorothy",
			PRNumber:          106,
			InitialHeadSHA:    "sha-106",
			RequiredReviewers: []string{"alice", "bob"},
			RequiredChecks:    []string{"ci/test", "ci/vet"},
			Connection:        "gh-sync-ambig-mcp",
			Operation:         "pr-view",
			SimulatedReplay:   true,
		}
		// One-shot query populates ChecksDetailed as well.
		qRep, qErr := eng.QueryPRStatusViaReflex(context.Background(), owner, spec)
		if qErr != nil || len(qRep.Snapshot.ChecksDetailed) != 2 || qRep.Snapshot.ChecksDetailed[0].EvidenceURL == "" {
			t.Fatalf("expected ChecksDetailed populated from statusCheckRollup, got %+v (err=%v)", qRep.Snapshot, qErr)
		}

		_, rule, cErr := eng.CreatePRTrackingRule(owner, spec)
		if cErr != nil {
			t.Fatalf("CreatePRTrackingRule: %v", cErr)
		}
		_, _, _ = eng.EnablePRTrackingRule(owner, rule.ID, "enable")

		clk.Advance(time.Second)
		outAmbig, ambErr := eng.PollPRTrackingRule(context.Background(), owner, rule.ID)
		if ambErr != nil || outAmbig.Outcome != "needs_model" || outAmbig.NotificationSent || outAmbig.PendingJudgmentID == "" {
			t.Fatalf("expected ambiguous snapshot deferred to Dot: out=%+v err=%v", outAmbig, ambErr)
		}

		// Verify bob's approval AND ci/test + ci/vet checks were synced into rule.WaitState BEFORE deferring alice!
		ruleNow, _ := eng.GetReflexRule(owner, rule.ID)
		if ruleNow.WaitState == nil ||
			ruleNow.WaitState.Approvals["bob"] != "approved" ||
			ruleNow.WaitState.Checks["ci/test"] != "passed" ||
			ruleNow.WaitState.Checks["ci/vet"] != "passed" {
			t.Fatalf("expected bob's approval and passing checks synced onto WaitState before ambiguous deferral, got %+v", ruleNow.WaitState)
		}
	})
}

// TestP402_ReviewRegressions_Margo verifies all 5 Margo inline review fixes:
//  1. Authoritative readback snapshots replace (not merely union) WaitState Approvals/Checks.
//  2. Ambiguous events (even with ReviewState="approved" or empty RequiredReviewers)
//     never fire a notification while reporting Outcome="needs_model".
//  3. A transiently failed notification run does not permanently burn the (rule, PR, head_sha)
//     business key; retrying after recovery emits exactly 1 notification and then deduplicates.
//  4. `p402-gh-replay` cannot be used in production CLI args to bypass write-verb checks.
//  5. Nil WaitState dry-run does not panic, unmatched events do not clobber exhausted
//     failed/needs_verification states, and PRBackoffPolicy clamps BaseDelayMS <= MaxDelayMS.
func TestP402_ReviewRegressions_Margo(t *testing.T) {
	t.Run("AuthoritativeReadbackClearsForgedOrDismissedWaitState", func(t *testing.T) {
		dataDir := t.TempDir()
		clk := newFakeClock(time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC))
		acp := &p212CountingACPFactory{}
		eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
		defer func() { _ = eng.Close() }()
		owner := p212OwnerCaller()

		fixture := newP402ReplayMCPFixture("gh-auth-replace-mcp")
		registerP402ReadOnlyMCP(t, eng, owner, "gh-auth-replace-mcp", "proj-dorothy", fixture)

		_, rule, cErr := eng.CreatePRTrackingRule(owner, model.PRTrackingSpec{
			Workspace:         "proj-dorothy",
			Recipient:         "master",
			Repo:              "klarkxy/dorothy",
			PRNumber:          201,
			InitialHeadSHA:    "sha-201",
			RequiredReviewers: []string{"alice"},
			RequiredChecks:    []string{"ci/test"},
			Connection:        "gh-auth-replace-mcp",
			Operation:         "pr-view",
			SimulatedReplay:   true,
		})
		if cErr != nil {
			t.Fatalf("CreatePRTrackingRule: %v", cErr)
		}
		_, _, _ = eng.EnablePRTrackingRule(owner, rule.ID, "enable")

		// Unverified webhook claims alice approved sha-201 (checks still missing -> stored in WaitState).
		clk.Advance(time.Second)
		_, _ = eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
			EventID: "ev-forged-approve", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 201,
			HeadSHA: "sha-201", Reviewer: "alice", ReviewState: "approved",
		})

		// Authoritative remote state has ci/test passed, but alice's approval was dismissed/absent!
		fixture.SetPayload(map[string]any{
			"object_ref": "pr:klarkxy/dorothy#201",
			"repo":       "klarkxy/dorothy",
			"pr_number":  201,
			"head_sha":   "sha-201",
			"url":        "https://github.com/klarkxy/dorothy/pull/201",
			"reviews":    []any{},
			"checks":     map[string]any{"ci/test": "passed"},
		})

		// Poll (and also a complete check event) MUST replace WaitState authoritatively -> ZERO notification!
		clk.Advance(time.Second)
		outPoll, pErr := eng.PollPRTrackingRule(context.Background(), owner, rule.ID)
		if pErr != nil || outPoll.NotificationSent || outPoll.Matched {
			t.Fatalf("authoritative readback omitting alice must clear forged/dismissed approval: out=%+v err=%v", outPoll, pErr)
		}
		ruleNow, _ := eng.GetReflexRule(owner, rule.ID)
		if ruleNow.WaitState == nil || ruleNow.WaitState.Approvals["alice"] != "" || ruleNow.WaitState.Checks["ci/test"] != "passed" {
			t.Fatalf("expected WaitState Approvals cleared and Checks replaced authoritatively, got %+v", ruleNow.WaitState)
		}
		if msgs, _ := eng.history.Recent(20); len(msgs) != 0 {
			t.Fatalf("expected 0 notifications when authoritative snapshot omits required approval, got %d", len(msgs))
		}
	})

	t.Run("AmbiguousEventWithApprovedStateAndZeroRequiredReviewersNeverFiresNotification", func(t *testing.T) {
		dataDir := t.TempDir()
		clk := newFakeClock(time.Date(2026, 12, 20, 18, 10, 0, 0, time.UTC))
		acp := &p212CountingACPFactory{}
		eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
		defer func() { _ = eng.Close() }()
		owner := p212OwnerCaller()

		fixture := newP402ReplayMCPFixture("gh-ambig-nofire-mcp")
		registerP402ReadOnlyMCP(t, eng, owner, "gh-ambig-nofire-mcp", "proj-dorothy", fixture)

		// Case A: Ambiguous=true alongside ReviewState="approved" MUST defer, NEVER notify!
		_, ruleA, _ := eng.CreatePRTrackingRule(owner, model.PRTrackingSpec{
			Workspace:         "proj-dorothy",
			Recipient:         "master",
			Repo:              "klarkxy/dorothy",
			PRNumber:          202,
			InitialHeadSHA:    "sha-202",
			RequiredReviewers: []string{"alice"},
			RequiredChecks:    []string{"ci/test"},
			Connection:        "gh-ambig-nofire-mcp",
			Operation:         "pr-view",
			SimulatedReplay:   true,
		})
		_, _, _ = eng.EnablePRTrackingRule(owner, ruleA.ID, "enable A")
		clk.Advance(time.Second)
		_, _ = eng.ProcessPRTrackingEvent(context.Background(), owner, ruleA.ID, model.PRTrackingEvent{
			EventID: "ev-chk-202", Kind: "pr.check", Repo: "klarkxy/dorothy", PRNumber: 202,
			HeadSHA: "sha-202", CheckName: "ci/test", CheckStatus: "passed",
		})
		clk.Advance(time.Second)
		outA, errA := eng.ProcessPRTrackingEvent(context.Background(), owner, ruleA.ID, model.PRTrackingEvent{
			EventID: "ev-ambig-approved-202", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 202,
			HeadSHA: "sha-202", Reviewer: "alice", ReviewState: "approved",
			Comment: "大致可以但先别合", Ambiguous: true,
		})
		if errA != nil || outA.Outcome != "needs_model" || outA.NotificationSent || outA.PendingJudgmentID == "" {
			t.Fatalf("ambiguous event with ReviewState=approved must defer without notifying: out=%+v err=%v", outA, errA)
		}

		// Case B: Empty RequiredReviewers + passing check + ambiguous comment on readback -> defer, NEVER notify!
		_, ruleB, _ := eng.CreatePRTrackingRule(owner, model.PRTrackingSpec{
			Workspace:       "proj-dorothy",
			Recipient:       "master",
			Repo:            "klarkxy/dorothy",
			PRNumber:        203,
			InitialHeadSHA:  "sha-203",
			RequiredChecks:  []string{"ci/test"},
			Connection:      "gh-ambig-nofire-mcp",
			Operation:       "pr-view",
			SimulatedReplay: true,
		})
		_, _, _ = eng.EnablePRTrackingRule(owner, ruleB.ID, "enable B")
		fixture.SetPayload(map[string]any{
			"object_ref": "pr:klarkxy/dorothy#203",
			"repo":       "klarkxy/dorothy",
			"pr_number":  203,
			"head_sha":   "sha-203",
			"url":        "https://github.com/klarkxy/dorothy/pull/203",
			"reviews": []any{
				map[string]any{"reviewer": "alice", "state": "COMMENTED", "commit_sha": "sha-203", "body": "大致可以"},
			},
			"checks": map[string]any{"ci/test": "passed"},
		})
		clk.Advance(time.Second)
		outB, errB := eng.PollPRTrackingRule(context.Background(), owner, ruleB.ID)
		if errB != nil || outB.Outcome != "needs_model" || outB.NotificationSent || outB.PendingJudgmentID == "" {
			t.Fatalf("empty RequiredReviewers with ambiguous snapshot must defer without notifying: out=%+v err=%v", outB, errB)
		}
		ruleBNow, _ := eng.GetReflexRule(owner, ruleB.ID)
		if ruleBNow.WaitState == nil || ruleBNow.WaitState.Checks["ci/test"] != "passed" {
			t.Fatalf("expected WaitState Checks synced before ambiguous deferral, got %+v", ruleBNow.WaitState)
		}
		if msgs, _ := eng.history.Recent(20); len(msgs) != 0 {
			t.Fatalf("expected 0 notifications across both ambiguous deferral cases, got %d", len(msgs))
		}
	})

	t.Run("TransientFailedNotificationRunRetriesAndDoesNotBurnBusinessKey", func(t *testing.T) {
		dataDir := t.TempDir()
		clk := newFakeClock(time.Date(2026, 12, 20, 18, 20, 0, 0, time.UTC))
		acp := &p212CountingACPFactory{}
		eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
		defer func() { _ = eng.Close() }()
		owner := p212OwnerCaller()

		fixture := newP402ReplayMCPFixture("gh-retry-key-mcp")
		registerP402ReadOnlyMCP(t, eng, owner, "gh-retry-key-mcp", "proj-dorothy", fixture)
		fixture.SetPayload(map[string]any{
			"object_ref": "pr:klarkxy/dorothy#204",
			"repo":       "klarkxy/dorothy",
			"pr_number":  204,
			"head_sha":   "sha-204",
			"url":        "https://github.com/klarkxy/dorothy/pull/204",
			"approvals":  map[string]any{"alice": "approved"},
			"checks":     map[string]any{"ci/test": "passed"},
		})

		verifyFalse := false
		_, rule, cErr := eng.CreatePRTrackingRule(owner, model.PRTrackingSpec{
			Workspace:          "proj-dorothy",
			Recipient:          "master",
			Repo:               "klarkxy/dorothy",
			PRNumber:           204,
			InitialHeadSHA:     "sha-204",
			RequiredReviewers:  []string{"alice"},
			RequiredChecks:     []string{"ci/test"},
			Connection:         "gh-retry-key-mcp",
			Operation:          "pr-view",
			VerifyBeforeNotify: &verifyFalse,
			SimulatedReplay:    true,
		})
		if cErr != nil {
			t.Fatalf("CreatePRTrackingRule: %v", cErr)
		}
		_, _, _ = eng.EnablePRTrackingRule(owner, rule.ID, "enable")

		// Inject a one-time transient 503 failure during finalizeReflexRuleRunLocked's ActionAppRefresh step.
		var observerCalls atomic.Int64
		eng.SetReflexActionObserver(func(_ context.Context, caller model.CallerIdentity, req model.ActionInvokeRequest) error {
			if caller.Kind == model.CallerReflexRule && req.Action == model.ActionAppRefresh {
				if observerCalls.Add(1) == 1 {
					return errors.New("transient 503 upstream timeout")
				}
			}
			return nil
		})
		defer eng.SetReflexActionObserver(nil)

		// Attempt 1: fails transiently during rule.Plan -> NotificationSent=false, Outcome="failed".
		clk.Advance(time.Second)
		out1, err1 := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
			EventID: "ev-204-attempt1", Kind: "pr.snapshot", Repo: "klarkxy/dorothy", PRNumber: 204,
			HeadSHA: "sha-204", Approvals: map[string]string{"alice": "approved"}, Checks: map[string]string{"ci/test": "passed"},
		})
		if err1 != nil || out1.NotificationSent || out1.Outcome != "failed" {
			t.Fatalf("expected transient failure on attempt 1, got out=%+v err=%v", out1, err1)
		}

		// Attempt 2: after transient outage clears, SAME business key retries and notifies ONCE!
		clk.Advance(time.Second)
		out2, err2 := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
			EventID: "ev-204-attempt2", Kind: "pr.snapshot", Repo: "klarkxy/dorothy", PRNumber: 204,
			HeadSHA: "sha-204", Approvals: map[string]string{"alice": "approved"}, Checks: map[string]string{"ci/test": "passed"},
		})
		if err2 != nil || !out2.NotificationSent || out2.Outcome != "notified" {
			t.Fatalf("expected failed business key to retry and notify once after recovery, got out=%+v err=%v", out2, err2)
		}

		// Attempt 3: now that notification SUCCEEDED, duplicate event is strictly deduplicated!
		clk.Advance(time.Second)
		out3, err3 := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
			EventID: "ev-204-attempt3-dup", Kind: "pr.snapshot", Repo: "klarkxy/dorothy", PRNumber: 204,
			HeadSHA: "sha-204", Approvals: map[string]string{"alice": "approved"}, Checks: map[string]string{"ci/test": "passed"},
		})
		if err3 != nil || out3.NotificationSent || !out3.Deduplicated || out3.Outcome != "duplicate_ignored" {
			t.Fatalf("expected succeeded notification to deduplicate on attempt 3, got out=%+v err=%v", out3, err3)
		}
		if msgs, _ := eng.history.Recent(20); len(msgs) != 1 {
			t.Fatalf("expected strictly 1 history notification after retry+dedup, got %d", len(msgs))
		}
	})

	t.Run("ReplayMarkerArgBypassBlocked", func(t *testing.T) {
		dataDir := t.TempDir()
		clk := newFakeClock(time.Date(2026, 12, 20, 18, 30, 0, 0, time.UTC))
		acp := &p212CountingACPFactory{}
		eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
		defer func() { _ = eng.Close() }()
		owner := p212OwnerCaller()

		fixture := newP402ReplayMCPFixture("gh-replay-sec-mcp")
		registerP402ReadOnlyMCP(t, eng, owner, "gh-replay-sec-mcp", "proj-dorothy", fixture)

		base := model.PRTrackingSpec{
			Workspace:       "proj-dorothy",
			Recipient:       "master",
			Repo:            "klarkxy/dorothy",
			PRNumber:        205,
			Connection:      "gh-replay-sec-mcp",
			Operation:       "pr-view",
			SimulatedReplay: true,
		}
		for _, bypassArgs := range [][]string{
			{"pr", "p402-gh-replay", "comment"},
			{"p402-gh-replay", "merge"},
			{"-test.run=^TestP402HelperProcess$", "--", "p402-gh-replay", "merge"},
			{"-test.run=^TestP402HelperProcess$", "--", "p402-gh-replay", "-X"},
		} {
			bad := base
			bad.CLIArgs = bypassArgs
			if _, _, err := eng.ValidatePRNotifyOnlyBoundary(bad); err == nil || err.Code != "pr_notify_only_violation" {
				t.Fatalf("expected pr_notify_only_violation for replay bypass args %v, got %v", bypassArgs, err)
			}
		}
	})

	t.Run("NilWaitStateDryRunAndExhaustedStatePreservationAndBackoffClamp", func(t *testing.T) {
		// 1. PRBackoffPolicy clamps default BaseDelayMS down to caller's MaxDelayMS.
		pol := (model.PRBackoffPolicy{MaxDelayMS: 1000}).Normalize()
		if pol.BaseDelayMS != 1000 || pol.MaxDelayMS != 1000 {
			t.Fatalf("expected BaseDelayMS clamped to MaxDelayMS=1000, got %+v", pol)
		}

		dataDir := t.TempDir()
		clk := newFakeClock(time.Date(2026, 12, 20, 18, 40, 0, 0, time.UTC))
		acp := &p212CountingACPFactory{}
		eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
		defer func() { _ = eng.Close() }()
		owner := p212OwnerCaller()

		fixture := newP402ReplayMCPFixture("gh-edge-mcp")
		registerP402ReadOnlyMCP(t, eng, owner, "gh-edge-mcp", "proj-dorothy", fixture)
		fixture.SetDisconnect("connection refused")

		_, rule, _ := eng.CreatePRTrackingRule(owner, model.PRTrackingSpec{
			Workspace:         "proj-dorothy",
			Recipient:         "master",
			Repo:              "klarkxy/dorothy",
			PRNumber:          206,
			InitialHeadSHA:    "sha-206",
			RequiredReviewers: []string{"alice"},
			RequiredChecks:    []string{"ci/test"},
			Connection:        "gh-edge-mcp",
			Operation:         "pr-view",
			Backoff:           model.PRBackoffPolicy{MaxAttempts: 1},
			SimulatedReplay:   true,
		})
		_, _, _ = eng.EnablePRTrackingRule(owner, rule.ID, "enable")

		// Exhaust backoff into failed state (1/1), then send an unmatched stale event -> MUST NOT reset to watching!
		clk.Advance(time.Second)
		outExh, _ := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
			EventID: "ev-exh-1", Kind: "pr.disconnected", Repo: "klarkxy/dorothy", PRNumber: 206, RemoteDisconnected: true,
		})
		if outExh.VerificationState != model.PRVerifyFailed {
			t.Fatalf("expected failed on 1/1 disconnect, got %+v", outExh)
		}
		clk.Advance(time.Second)
		outStale, _ := eng.ProcessPRTrackingEvent(context.Background(), owner, rule.ID, model.PRTrackingEvent{
			EventID: "ev-stale-after-fail", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 206,
			HeadSHA: "sha-old-999", Reviewer: "alice", ReviewState: "approved",
		})
		if outStale.VerificationState != model.PRVerifyFailed {
			t.Fatalf("unmatched stale event must not clobber exhausted failed state back to watching: %+v", outStale)
		}

		// ClearCondition on rule -> DryRunPRTrackingRule with nil WaitState must NOT panic!
		if _, upErr := eng.UpdateReflexRule(owner, rule.ID, model.ReflexRuleUpdateRequest{
			ClearCondition: true,
			ChangeReason:   "clear condition for nil wsSim regression test",
		}); upErr != nil {
			t.Fatalf("UpdateReflexRule ClearCondition: %v", upErr)
		}
		dryRep, dryErr := eng.DryRunPRTrackingRule(context.Background(), owner, rule.ID, nil, []model.PRTrackingEvent{
			{EventID: "dry-nil-ws", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 206},
		})
		if dryErr != nil || len(dryRep.ReplaySteps) != 1 {
			t.Fatalf("DryRunPRTrackingRule with cleared condition should not panic/fail: rep=%+v err=%v", dryRep, dryErr)
		}
	})
}
