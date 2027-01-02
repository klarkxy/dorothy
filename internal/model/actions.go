package model

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// RestrictedCallerEnv marks managed Agent subprocesses so dorothy never falls
// back to reading <data-dir>/ipc.json when credentials are missing or cleared.
const RestrictedCallerEnv = "DOROTHY_RESTRICTED"

// WithoutRestrictedEnv strips owner and data-directory discovery variables
// from managed Agent subprocess environments (D134, V2-70).
func WithoutRestrictedEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		k, _, _ := strings.Cut(entry, "=")
		switch {
		case strings.EqualFold(k, LocalOwnerTokenEnv),
			strings.EqualFold(k, "DOROTHY_HOME"):
			continue
		default:
			out = append(out, entry)
		}
	}
	return out
}

type ActionName string

const (
	ActionList                     ActionName = "action.list"
	ActionStatusGet                ActionName = "status.get"
	ActionAgentList                ActionName = "agent.list"
	ActionConfigList               ActionName = "config.list"
	ActionConfigDescribe           ActionName = "config.describe"
	ActionConfigGet                ActionName = "config.get"
	ActionConfigSet                ActionName = "config.set"
	ActionConfigReset              ActionName = "config.reset"
	ActionConfigHistory            ActionName = "config.history"
	ActionConfigRollback           ActionName = "config.rollback"
	ActionHarnessList              ActionName = "harness.list"
	ActionHarnessStatus            ActionName = "harness.status"
	ActionHarnessProbe             ActionName = "harness.probe"
	ActionHarnessPolicyGet         ActionName = "harness.policy.get"
	ActionHarnessPolicySet         ActionName = "harness.policy.set"
	ActionModelPolicySet           ActionName = "model.policy.set"
	ActionMessageWithdraw          ActionName = "message.withdraw"
	ActionHistoryRecent            ActionName = "history.recent"
	ActionHistorySearch            ActionName = "history.search"
	ActionHistoryGet               ActionName = "history.get"
	ActionAgreementList            ActionName = "agreement.list"
	ActionAgreementAdd             ActionName = "agreement.add"
	ActionAgreementRemove          ActionName = "agreement.remove"
	ActionCognitionList            ActionName = "cognition.list"
	ActionCognitionHistory         ActionName = "cognition.history"
	ActionCognitionAdd             ActionName = "cognition.add"
	ActionCognitionUpdate          ActionName = "cognition.update"
	ActionCognitionRemove          ActionName = "cognition.remove"
	ActionReminderList             ActionName = "reminder.list"
	ActionReminderAdd              ActionName = "reminder.add"
	ActionReminderPause            ActionName = "reminder.pause"
	ActionReminderResume           ActionName = "reminder.resume"
	ActionReminderDelete           ActionName = "reminder.delete"
	ActionReminderTriggers         ActionName = "reminder.triggers"
	ActionReminderAck              ActionName = "reminder.ack"
	ActionTaskList                 ActionName = "task.list"
	ActionTaskCreate               ActionName = "task.create"
	ActionTaskGet                  ActionName = "task.get"
	ActionTaskUpdate               ActionName = "task.update"
	ActionTaskReport               ActionName = "task.report"
	ActionTaskComplete             ActionName = "task.complete"
	ActionTaskCancel               ActionName = "task.cancel"
	ActionTaskAttempts             ActionName = "task.attempts"
	ActionTaskRetry                ActionName = "task.retry"
	ActionTaskTakeover             ActionName = "task.takeover"
	ActionTaskVerify               ActionName = "task.verify"
	ActionWorkspaceList            ActionName = "workspace.list"
	ActionWorkspaceGet             ActionName = "workspace.get"
	ActionWorkspaceResolve         ActionName = "workspace.resolve"
	ActionBranchList               ActionName = "branch.list"
	ActionBranchAdvance            ActionName = "branch.advance"
	ActionNotificationList         ActionName = "notification.list"
	ActionNotificationAck          ActionName = "notification.ack"
	ActionBrowserAction            ActionName = "browser.action"
	ActionSegmentList              ActionName = "segment.list"
	ActionSegmentTree              ActionName = "segment.tree"
	ActionSegmentRead              ActionName = "segment.read"
	ActionSegmentFork              ActionName = "segment.fork"
	ActionSegmentMessage           ActionName = "segment.message"
	ActionSegmentSteer             ActionName = "segment.steer"
	ActionSegmentTakeover          ActionName = "segment.takeover"
	ActionSegmentRelease           ActionName = "segment.release"
	ActionSegmentPause             ActionName = "segment.pause"
	ActionSegmentResume            ActionName = "segment.resume"
	ActionSegmentCancel            ActionName = "segment.cancel"
	ActionSegmentSeal              ActionName = "segment.seal"
	ActionSegmentMerge             ActionName = "segment.merge"
	ActionSegmentRotate            ActionName = "segment.rotate"
	ActionDreamTrigger             ActionName = "dream.trigger"
	ActionDreamCandidate           ActionName = "dream.candidate"
	ActionReflexList               ActionName = "reflex.list"
	ActionReflexSave               ActionName = "reflex.save"
	ActionReflexTestRun            ActionName = "reflex.test_run"
	ActionReflexEnable             ActionName = "reflex.enable"
	ActionReflexUpdate             ActionName = "reflex.update"
	ActionReflexPause              ActionName = "reflex.pause"
	ActionReflexResume             ActionName = "reflex.resume"
	ActionReflexRollback           ActionName = "reflex.rollback"
	ActionReflexRevoke             ActionName = "reflex.revoke"
	ActionReflexRuns               ActionName = "reflex.runs"
	ActionReflexCandidateList      ActionName = "reflex.candidate.list"
	ActionReflexCandidateAdd       ActionName = "reflex.candidate.add"
	ActionReflexGrantManage        ActionName = "reflex.grant.manage"
	ActionAppList                  ActionName = "app.list"
	ActionAppRegister              ActionName = "app.register"
	ActionAppRemove                ActionName = "app.remove"
	ActionAppProbe                 ActionName = "app.probe"
	ActionAppRevoke                ActionName = "app.revoke"
	ActionAppInvoke                ActionName = "app.invoke"
	ActionAppRefresh               ActionName = "app.refresh"
	ActionAppWatch                 ActionName = "app.watch"
	ActionAppWatchList             ActionName = "app.watch.list"
	ActionAppEvent                 ActionName = "app.event"
	ActionWorkflowPlan             ActionName = "workflow.plan"
	ActionWorkflowGet              ActionName = "workflow.get"
	ActionWorkflowInspect          ActionName = "workflow.inspect"
	ActionWorkflowDispatch         ActionName = "workflow.dispatch"
	ActionWorkflowArtifactSubmit   ActionName = "workflow.artifact.submit"
	ActionWorkflowAcceptanceUpdate ActionName = "workflow.acceptance.update"
	ActionWorkflowReviewStart      ActionName = "workflow.review.start"
	ActionWorkflowReviewVerdict    ActionName = "workflow.review.verdict"
	ActionWorkflowRework           ActionName = "workflow.rework"
	ActionWorkflowAccept           ActionName = "workflow.accept"
	ActionWorkflowDisconnect       ActionName = "workflow.disconnect"
	ActionWorkflowVerify           ActionName = "workflow.verify"
	ActionWorkflowTakeover         ActionName = "workflow.takeover"
	ActionWorkflowMasterTakeover   ActionName = "workflow.master.takeover"
	ActionWorkflowMasterPrompt     ActionName = "workflow.master.prompt"
	ActionWorkflowMasterRelease    ActionName = "workflow.master.release"
	ActionWorkflowCancel           ActionName = "workflow.cancel"
	ActionViewBind                 ActionName = "view.bind"
	ActionViewRefresh              ActionName = "view.refresh"
	ActionViewPin                  ActionName = "view.pin"
	ActionViewUnpin                ActionName = "view.unpin"
	ActionViewPinList              ActionName = "view.pin.list"
	ActionViewPinRename            ActionName = "view.pin.rename"
	ActionViewPinReorder           ActionName = "view.pin.reorder"
	ActionViewPinReopen            ActionName = "view.pin.reopen"
	ActionViewPinCleanup           ActionName = "view.pin.cleanup"
	ActionViewReflexPropose        ActionName = "view.reflex.propose"
	ActionViewReflexEnable         ActionName = "view.reflex.enable"
	ActionViewReflexReject         ActionName = "view.reflex.reject"
	ActionViewReflexDiscover       ActionName = "view.reflex.discover"
)

type RetryClass string

const (
	RetryIdempotentRead  RetryClass = "idempotent_read"
	RetryIdempotentWrite RetryClass = "idempotent_write"
	RetryNonIdempotent   RetryClass = "non_idempotent"
)

// ActionSpec is the single declarative definition of a dorothy action shared across
// CLI discovery/help, HTTP IPC, App views, Batch/PTC, and reflex rules (D132, D135).
type ActionSpec struct {
	Name        ActionName `json:"name"`
	Object      string     `json:"object"`
	Summary     string     `json:"summary"`
	CLIUsage    string     `json:"cli_usage,omitempty"`
	HTTPMethod  string     `json:"http_method"`
	HTTPPath    string     `json:"http_path"`
	Mutating    bool       `json:"mutating"`
	Composable  bool       `json:"composable,omitempty"`
	Retry       RetryClass `json:"retry"`
	ResultLimit int        `json:"result_limit,omitempty"`
}

var builtinActions = []ActionSpec{
	{Name: ActionList, Object: "action", Summary: "List permitted dorothy actions for current caller", CLIUsage: "dorothy actions", HTTPMethod: "GET", HTTPPath: "/v1/actions", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 64},
	{Name: ActionStatusGet, Object: "status", Summary: "Read Core runtime, segment, and memory counts", CLIUsage: "dorothy status", HTTPMethod: "GET", HTTPPath: "/v1/status", Mutating: false, Composable: true, Retry: RetryIdempotentRead},
	{Name: ActionAgentList, Object: "agent", Summary: "List discovered local ACP harnesses and models", HTTPMethod: "GET", HTTPPath: "/v1/agents", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 64},
	{Name: ActionConfigList, Object: "config", Summary: "List self-describing Core configuration fields and constraints", CLIUsage: "dorothy config list", HTTPMethod: "GET", HTTPPath: "/v1/config/schema", Mutating: false, Composable: true, Retry: RetryIdempotentRead},
	{Name: ActionConfigDescribe, Object: "config", Summary: "Describe configuration constraints, timing, and dynamic harness/model availability", CLIUsage: "dorothy config describe [--key <k>]", HTTPMethod: "GET", HTTPPath: "/v1/config/describe", Mutating: false, Composable: true, Retry: RetryIdempotentRead},
	{Name: ActionConfigGet, Object: "config", Summary: "Read redacted Core configuration with saved, pending, and actual runtime values", CLIUsage: "dorothy config get [--branch <ref>] [--key <k>]", HTTPMethod: "GET", HTTPPath: "/v1/config", Mutating: false, Composable: true, Retry: RetryIdempotentRead},
	{Name: ActionConfigSet, Object: "config", Summary: "Update Core configuration with version checking and secret redaction", CLIUsage: "dorothy config set [--expected-version <v>] [--theme <t>] [--font-size <n>] [--address <a>] [--harness <h>] [--model <m>] [--effort <e>]", HTTPMethod: "POST", HTTPPath: "/v1/config", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionConfigReset, Object: "config", Summary: "Reset one or more configuration keys to defaults", CLIUsage: "dorothy config reset --key <k> [--expected-version <v>]", HTTPMethod: "POST", HTTPPath: "/v1/config/reset", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionConfigHistory, Object: "config", Summary: "List sanitized configuration revision history", CLIUsage: "dorothy config history", HTTPMethod: "GET", HTTPPath: "/v1/config/history", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionConfigRollback, Object: "config", Summary: "Rollback configuration to a prior sanitized revision without restoring revoked permissions", CLIUsage: "dorothy config rollback --version <v> [--expected-version <v>]", HTTPMethod: "POST", HTTPPath: "/v1/config/rollback", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionHarnessList, Object: "harness", Summary: "List local harness instances with login isolation, availability, and effective model permissions", CLIUsage: "dorothy harness list", HTTPMethod: "GET", HTTPPath: "/v1/harnesses", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 64},
	{Name: ActionHarnessStatus, Object: "harness", Summary: "Read saved, pending, and actual verified harness/model state for a branch", CLIUsage: "dorothy harness status [--branch <ref>]", HTTPMethod: "GET", HTTPPath: "/v1/harness/status", Mutating: false, Composable: true, Retry: RetryIdempotentRead},
	{Name: ActionHarnessProbe, Object: "harness", Summary: "Probe a local harness instance and refresh its model catalog while retaining saved rules", CLIUsage: "dorothy harness probe --id <harness-id>", HTTPMethod: "POST", HTTPPath: "/v1/harnesses/{id}/probe", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionHarnessPolicyGet, Object: "harness", Summary: "Inspect per-harness model permission policy and login isolation state", CLIUsage: "dorothy harness policy get --id <harness-id>", HTTPMethod: "GET", HTTPPath: "/v1/harnesses/{id}/policy", Mutating: false, Composable: true, Retry: RetryIdempotentRead},
	{Name: ActionHarnessPolicySet, Object: "harness", Summary: "Update per-harness model permission policy (allow_all, denylist, allowlist)", CLIUsage: "dorothy harness policy set --id <harness-id> [--mode allow_all|denylist|allowlist] [--dry-run]", HTTPMethod: "POST", HTTPPath: "/v1/harnesses/{id}/policy", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionModelPolicySet, Object: "harness", Summary: "Update per-model manual and autonomous permissions for a specific harness and real model ID", CLIUsage: "dorothy model policy set --harness <id> --model <model-id> [--allow-use=true|false] [--allow-autonomous=true|false]", HTTPMethod: "POST", HTTPPath: "/v1/harnesses/{id}/models/{model_id}/policy", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionMessageWithdraw, Object: "message", Summary: "Withdraw a pending, waiting, or in-flight master message", CLIUsage: "dorothy message withdraw --id <msg-id>", HTTPMethod: "POST", HTTPPath: "/v1/messages/{id}/withdraw", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionHistoryRecent, Object: "history", Summary: "Read recent conversation turns within allowed scope", CLIUsage: "dorothy history recent [--limit N]", HTTPMethod: "GET", HTTPPath: "/v1/history/recent", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionHistorySearch, Object: "history", Summary: "Search conversation history within allowed scope", CLIUsage: "dorothy history search <query> [--limit N]", HTTPMethod: "GET", HTTPPath: "/v1/history/search", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionHistoryGet, Object: "history", Summary: "Fetch a history message by ID within allowed scope", CLIUsage: "dorothy history get <msg-id>", HTTPMethod: "GET", HTTPPath: "/v1/history/msg/{id}", Mutating: false, Composable: true, Retry: RetryIdempotentRead},
	{Name: ActionAgreementList, Object: "agreement", Summary: "List active or all master agreements", CLIUsage: "dorothy agreement list [--all]", HTTPMethod: "GET", HTTPPath: "/v1/agreements", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionAgreementAdd, Object: "agreement", Summary: "Record a standing agreement backed by a verified master message", CLIUsage: "dorothy agreement add --source-msg <id> (--text <text> | --stdin | --file <path> | --json-stdin)", HTTPMethod: "POST", HTTPPath: "/v1/agreements", Mutating: true, Composable: true, Retry: RetryNonIdempotent},
	{Name: ActionAgreementRemove, Object: "agreement", Summary: "Deactivate an agreement by ID", CLIUsage: "dorothy agreement remove --id <id>", HTTPMethod: "POST", HTTPPath: "/v1/agreements/{id}/remove", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionCognitionList, Object: "cognition", Summary: "List active or all cognitions within scope", CLIUsage: "dorothy cognition list [--all]", HTTPMethod: "GET", HTTPPath: "/v1/cognitions", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionCognitionHistory, Object: "cognition", Summary: "Read version history of a cognition", CLIUsage: "dorothy cognition history --id <id>", HTTPMethod: "GET", HTTPPath: "/v1/cognitions/{id}/history", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionCognitionAdd, Object: "cognition", Summary: "Add a versioned cognition entry", CLIUsage: "dorothy cognition add (--text <text> | --stdin | --file <path> | --json-stdin) [--reason <r>] [--pinned]", HTTPMethod: "POST", HTTPPath: "/v1/cognitions", Mutating: true, Composable: true, Retry: RetryNonIdempotent},
	{Name: ActionCognitionUpdate, Object: "cognition", Summary: "Update or pin an existing cognition entry", CLIUsage: "dorothy cognition update --id <id> (--text <text> | --stdin | --file <path> | --json-stdin) [--reason <r>]", HTTPMethod: "POST", HTTPPath: "/v1/cognitions/{id}", Mutating: true, Composable: true, Retry: RetryNonIdempotent},
	{Name: ActionCognitionRemove, Object: "cognition", Summary: "Deactivate a cognition entry", CLIUsage: "dorothy cognition remove --id <id>", HTTPMethod: "POST", HTTPPath: "/v1/cognitions/{id}/remove", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionReminderList, Object: "reminder", Summary: "List scheduled reminders", CLIUsage: "dorothy reminder list [--all]", HTTPMethod: "GET", HTTPPath: "/v1/reminders", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionReminderAdd, Object: "reminder", Summary: "Schedule a one-shot or recurring reminder", CLIUsage: "dorothy reminder add (--when <time> | --cron <expr>) [--tz <iana>] [--missed-policy coalesce|skip|catch_up] [--unless-reply <exact-text>] (--text <text> | --stdin | --file <path> | --json-stdin)", HTTPMethod: "POST", HTTPPath: "/v1/reminders", Mutating: true, Composable: true, Retry: RetryNonIdempotent},
	{Name: ActionReminderPause, Object: "reminder", Summary: "Pause an active reminder", CLIUsage: "dorothy reminder pause --id <id>", HTTPMethod: "POST", HTTPPath: "/v1/reminders/{id}/pause", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionReminderResume, Object: "reminder", Summary: "Resume a paused reminder", CLIUsage: "dorothy reminder resume --id <id>", HTTPMethod: "POST", HTTPPath: "/v1/reminders/{id}/resume", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionReminderDelete, Object: "reminder", Summary: "Cancel a reminder", CLIUsage: "dorothy reminder delete --id <id>", HTTPMethod: "POST", HTTPPath: "/v1/reminders/{id}/delete", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionReminderTriggers, Object: "reminder", Summary: "List durable reminder trigger records and delivery state", CLIUsage: "dorothy reminder triggers [--reminder <id>] [--pending-view]", HTTPMethod: "GET", HTTPPath: "/v1/reminders/triggers", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionReminderAck, Object: "reminder", Summary: "Acknowledge viewing a delivered or pending reminder trigger", CLIUsage: "dorothy reminder ack --id <trigger-id>", HTTPMethod: "POST", HTTPPath: "/v1/reminders/triggers/{id}/ack", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionWorkspaceList, Object: "workspace", Summary: "List local workspaces within caller scope", CLIUsage: "dorothy workspace list", HTTPMethod: "GET", HTTPPath: "/v1/workspaces", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionWorkspaceGet, Object: "workspace", Summary: "Read a workspace and its write-lease status by ID", CLIUsage: "dorothy workspace get --id <ws-id>", HTTPMethod: "GET", HTTPPath: "/v1/workspaces/{id}", Mutating: false, Composable: true, Retry: RetryIdempotentRead},
	{Name: ActionWorkspaceResolve, Object: "workspace", Summary: "Resolve or implicitly create a workspace for a local path", CLIUsage: "dorothy workspace resolve --path <dir> [--name <name>]", HTTPMethod: "POST", HTTPPath: "/v1/workspaces/resolve", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionBranchList, Object: "branch", Summary: "List branch refs and current head segments", CLIUsage: "dorothy branch list", HTTPMethod: "GET", HTTPPath: "/v1/branches", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionBranchAdvance, Object: "branch", Summary: "Atomically advance a branch head segment with optimistic ref version", HTTPMethod: "POST", HTTPPath: "/v1/branches/advance", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionNotificationList, Object: "notification", Summary: "List pending-view or all Core notifications", CLIUsage: "dorothy notifications list [--all]", HTTPMethod: "GET", HTTPPath: "/v1/notifications/pending", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionNotificationAck, Object: "notification", Summary: "Acknowledge a pending notification as viewed by master", CLIUsage: "dorothy notifications ack --id <id>", HTTPMethod: "POST", HTTPPath: "/v1/notifications/{id}/ack", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionTaskList, Object: "task", Summary: "List managed tasks within caller scope (paginated)", CLIUsage: "dorothy task list [--workspace <ws>] [--status <s>] [--page <n>] [--page-size <n>]", HTTPMethod: "GET", HTTPPath: "/v1/tasks", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionTaskCreate, Object: "task", Summary: "Create a managed task (auto-resolving workspace from path when provided)", CLIUsage: "dorothy task create --title <t> [--workspace <ws-id>] [--path <dir>] [--branch <ref>]", HTTPMethod: "POST", HTTPPath: "/v1/tasks", Mutating: true, Composable: true, Retry: RetryNonIdempotent},
	{Name: ActionTaskGet, Object: "task", Summary: "Read a managed task within caller scope", CLIUsage: "dorothy task get --id <task-id>", HTTPMethod: "GET", HTTPPath: "/v1/tasks/{id}", Mutating: false, Composable: true, Retry: RetryIdempotentRead},
	{Name: ActionTaskUpdate, Object: "task", Summary: "Update a managed task with optimistic version check", CLIUsage: "dorothy task update --id <task-id> --expected-version <v> [--status <s>] [--note <n>]", HTTPMethod: "POST", HTTPPath: "/v1/tasks/{id}", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionTaskReport, Object: "task", Summary: "Report progress or evidence for an assigned task", CLIUsage: "dorothy task report --id <task-id> --note <n> [--evidence <e>]", HTTPMethod: "POST", HTTPPath: "/v1/tasks/{id}/report", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionTaskComplete, Object: "task", Summary: "Accept and close a managed task", CLIUsage: "dorothy task complete --id <task-id>", HTTPMethod: "POST", HTTPPath: "/v1/tasks/{id}/complete", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionTaskCancel, Object: "task", Summary: "Cancel a managed task", CLIUsage: "dorothy task cancel --id <task-id>", HTTPMethod: "POST", HTTPPath: "/v1/tasks/{id}/cancel", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionTaskAttempts, Object: "task", Summary: "Inspect task attempts, pending external writes, and stale receipts", CLIUsage: "dorothy task attempts --id <task-id>", HTTPMethod: "GET", HTTPPath: "/v1/tasks/{id}/attempts", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionTaskRetry, Object: "task", Summary: "Trigger bounded safe retry on a task's original harness and model", CLIUsage: "dorothy task retry --id <task-id>", HTTPMethod: "POST", HTTPPath: "/v1/tasks/{id}/retry", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionTaskTakeover, Object: "task", Summary: "Perform Dot-judged cross-harness forked takeover for a task", CLIUsage: "dorothy task takeover --id <task-id> [--harness <h>] [--model <m>] [--worktree <dir>]", HTTPMethod: "POST", HTTPPath: "/v1/tasks/{id}/takeover", Mutating: true, Composable: false, Retry: RetryNonIdempotent},
	{Name: ActionTaskVerify, Object: "task", Summary: "Verify pending external write or local process state for a task", CLIUsage: "dorothy task verify --id <task-id> [--op <op-id>] [--result-ref <ref>]", HTTPMethod: "POST", HTTPPath: "/v1/tasks/{id}/verify", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionBrowserAction, Object: "browser", Summary: "Execute a managed Playwright browser action", CLIUsage: "dorothy browser <subcommand>", HTTPMethod: "POST", HTTPPath: "/v1/browser/action", Mutating: true, Composable: false, Retry: RetryNonIdempotent},
	{Name: ActionSegmentList, Object: "segment", Summary: "List active branch refs and segment nodes within caller scope", CLIUsage: "dorothy segment list", HTTPMethod: "GET", HTTPPath: "/v1/segments", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionSegmentTree, Object: "segment", Summary: "Inspect the Segment DAG topology tree", CLIUsage: "dorothy segment tree", HTTPMethod: "GET", HTTPPath: "/v1/segments/tree", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionSegmentRead, Object: "segment", Summary: "Read a segment document and metadata without preempting its controller", CLIUsage: "dorothy history read --segment <id>", HTTPMethod: "GET", HTTPPath: "/v1/segments/{id}", Mutating: false, Composable: true, Retry: RetryIdempotentRead},
	{Name: ActionSegmentFork, Object: "segment", Summary: "Fork a derived segment with monotonic-narrowing scope", CLIUsage: "dorothy segment fork [--parent <id>] [--branch <ref>] [--role <branch|task>] [--brief <text>]", HTTPMethod: "POST", HTTPPath: "/v1/segments/fork", Mutating: true, Composable: false, Retry: RetryNonIdempotent},
	{Name: ActionSegmentMessage, Object: "segment", Summary: "Append a message to a target segment with control-version verification", CLIUsage: "dorothy segment message --id <id> (--text <text> | --stdin | --file <path>)", HTTPMethod: "POST", HTTPPath: "/v1/segments/{id}/messages", Mutating: true, Composable: false, Retry: RetryNonIdempotent},
	{Name: ActionSegmentSteer, Object: "segment", Summary: "Send soft boundary or --interrupt hard steering guidance to a running background segment", CLIUsage: "dorothy segment steer --id <id> (--text <text> | --stdin | --file <path>) [--interrupt]", HTTPMethod: "POST", HTTPPath: "/v1/segments/{id}/steer", Mutating: true, Composable: false, Retry: RetryNonIdempotent},
	{Name: ActionSegmentTakeover, Object: "segment", Summary: "Take over a branch segment with expected control version", CLIUsage: "dorothy segment takeover --id <id|ref> --expected-version <v>", HTTPMethod: "POST", HTTPPath: "/v1/segments/{id}/takeover", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionSegmentRelease, Object: "segment", Summary: "Hand back a taken-over branch segment and sync updated task requirements", CLIUsage: "dorothy segment release --id <id|ref> --expected-version <v> [--note <n>]", HTTPMethod: "POST", HTTPPath: "/v1/segments/{id}/release", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionSegmentPause, Object: "segment", Summary: "Pause an active segment without blocking other segments", CLIUsage: "dorothy segment pause --id <id|ref> [--reason <r>]", HTTPMethod: "POST", HTTPPath: "/v1/segments/{id}/pause", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionSegmentResume, Object: "segment", Summary: "Resume a paused segment", CLIUsage: "dorothy segment resume --id <id|ref>", HTTPMethod: "POST", HTTPPath: "/v1/segments/{id}/resume", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionSegmentCancel, Object: "segment", Summary: "Cancel an active segment and revoke its attempt credentials", CLIUsage: "dorothy segment cancel --id <id|ref> [--reason <r>]", HTTPMethod: "POST", HTTPPath: "/v1/segments/{id}/cancel", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionSegmentSeal, Object: "segment", Summary: "Write handoff footer and permanently seal a segment read-only", CLIUsage: "dorothy segment seal --id <id> [--summary <s>]", HTTPMethod: "POST", HTTPPath: "/v1/segments/{id}/seal", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionSegmentMerge, Object: "segment", Summary: "Merge a sealed segment handoff into the latest head of target branch", CLIUsage: "dorothy segment merge --id <id> [--target <ref>]", HTTPMethod: "POST", HTTPPath: "/v1/segments/{id}/merge", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionSegmentRotate, Object: "segment", Summary: "Seal or mark the active segment for rotation", CLIUsage: "dorothy segment rotate [--reason <r>] [--force]", HTTPMethod: "POST", HTTPPath: "/v1/segment/rotate", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionDreamTrigger, Object: "dream", Summary: "Trigger a read-only dream reflection pass", CLIUsage: "dorothy dream trigger", HTTPMethod: "POST", HTTPPath: "/v1/dream/trigger", Mutating: true, Composable: false, Retry: RetryNonIdempotent},
	{Name: ActionDreamCandidate, Object: "dream", Summary: "Submit cognition or reflex candidates from a dream segment", HTTPMethod: "POST", HTTPPath: "/v1/dream/candidates", Mutating: true, Composable: true, Retry: RetryNonIdempotent},
	{Name: ActionReflexList, Object: "reflex", Summary: "List persistent reflex rules", CLIUsage: "dorothy reflex list [--all]", HTTPMethod: "GET", HTTPPath: "/v1/reflex/rules", Mutating: false, Composable: false, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionReflexSave, Object: "reflex", Summary: "Save an eligible temporary reflex pipeline as a draft persistent rule", CLIUsage: "dorothy reflex save (--file <path> | --json-stdin | --stdin)", HTTPMethod: "POST", HTTPPath: "/v1/reflex/rules", Mutating: true, Composable: false, Retry: RetryNonIdempotent},
	{Name: ActionReflexTestRun, Object: "reflex", Summary: "Dry-run a persistent reflex rule or candidate with zero side effects", CLIUsage: "dorothy reflex test-run --id <id>", HTTPMethod: "POST", HTTPPath: "/v1/reflex/rules/{id}/test-run", Mutating: false, Composable: false, Retry: RetryIdempotentRead},
	{Name: ActionReflexEnable, Object: "reflex", Summary: "Enable a persistent reflex rule after verifying live owner grant and scope", CLIUsage: "dorothy reflex enable --id <id> [--grant <grant-id>]", HTTPMethod: "POST", HTTPPath: "/v1/reflex/rules/{id}/enable", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionReflexUpdate, Object: "reflex", Summary: "Create a new monotonic version of a persistent reflex rule", CLIUsage: "dorothy reflex update --id <id> (--file <path> | --json-stdin | --stdin)", HTTPMethod: "POST", HTTPPath: "/v1/reflex/rules/{id}/update", Mutating: true, Composable: false, Retry: RetryNonIdempotent},
	{Name: ActionReflexPause, Object: "reflex", Summary: "Pause an enabled persistent reflex rule immediately", CLIUsage: "dorothy reflex pause --id <id>", HTTPMethod: "POST", HTTPPath: "/v1/reflex/rules/{id}/pause", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionReflexResume, Object: "reflex", Summary: "Resume a paused persistent reflex rule after re-verifying live grant", CLIUsage: "dorothy reflex resume --id <id>", HTTPMethod: "POST", HTTPPath: "/v1/reflex/rules/{id}/resume", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionReflexRollback, Object: "reflex", Summary: "Roll back a persistent reflex rule to a prior version as a new revision", CLIUsage: "dorothy reflex rollback --id <id> --version <n>", HTTPMethod: "POST", HTTPPath: "/v1/reflex/rules/{id}/rollback", Mutating: true, Composable: false, Retry: RetryNonIdempotent},
	{Name: ActionReflexRevoke, Object: "reflex", Summary: "Permanently revoke a persistent reflex rule", CLIUsage: "dorothy reflex revoke --id <id>", HTTPMethod: "POST", HTTPPath: "/v1/reflex/rules/{id}/revoke", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionReflexRuns, Object: "reflex", Summary: "List durable execution ledger records for persistent reflex rules", CLIUsage: "dorothy reflex runs [--rule <id>]", HTTPMethod: "GET", HTTPPath: "/v1/reflex/runs", Mutating: false, Composable: false, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionReflexCandidateList, Object: "reflex", Summary: "List isolated persistent reflex candidates", CLIUsage: "dorothy reflex candidate list", HTTPMethod: "GET", HTTPPath: "/v1/reflex/candidates", Mutating: false, Composable: false, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionReflexCandidateAdd, Object: "reflex", Summary: "Propose an isolated persistent reflex candidate without scheduling privileges", CLIUsage: "dorothy reflex candidate add (--file <path> | --json-stdin | --stdin)", HTTPMethod: "POST", HTTPPath: "/v1/reflex/candidates", Mutating: true, Composable: false, Retry: RetryNonIdempotent},
	{Name: ActionReflexGrantManage, Object: "reflex", Summary: "Create, narrow, or revoke durable owner authorization grants for persistent reflex rules", CLIUsage: "dorothy reflex grant <list|add|narrow|revoke>", HTTPMethod: "POST", HTTPPath: "/v1/reflex/grants", Mutating: true, Composable: false, Retry: RetryNonIdempotent},
	{Name: ActionAppList, Object: "app", Summary: "List explicitly registered external CLI/MCP capability connections and managed operations", CLIUsage: "dorothy app list [--all]", HTTPMethod: "GET", HTTPPath: "/v1/apps", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionAppRegister, Object: "app", Summary: "Register or update an explicit CLI, standard MCP, or external page capability connection", CLIUsage: "dorothy app register (--json-stdin | --file <path>)", HTTPMethod: "POST", HTTPPath: "/v1/apps/register", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionAppRemove, Object: "app", Summary: "Disconnect and remove a managed capability connection without killing external user services", CLIUsage: "dorothy app remove <connection>", HTTPMethod: "POST", HTTPPath: "/v1/apps/{name}/remove", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionAppProbe, Object: "app", Summary: "Probe connection health, credentials presence, and discover MCP tool schemas", CLIUsage: "dorothy app probe <connection>", HTTPMethod: "POST", HTTPPath: "/v1/apps/{name}/probe", Mutating: false, Composable: true, Retry: RetryIdempotentRead},
	{Name: ActionAppRevoke, Object: "app", Summary: "Revoke a single dorothy app operation immediately without touching harness config", CLIUsage: "dorothy app revoke <connection> <operation> [--reason <r>]", HTTPMethod: "POST", HTTPPath: "/v1/apps/{name}/ops/{op}/revoke", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionAppInvoke, Object: "app", Summary: "Invoke an explicitly exposed managed CLI or MCP operation with four-state readback", CLIUsage: "dorothy app <connection> <operation> [--object <ref>] [--revision <rev>] [--stdin | --json-stdin | --file <path>] [-- <args...>]", HTTPMethod: "POST", HTTPPath: "/v1/apps/{name}/ops/{op}/invoke", Mutating: true, Composable: true, Retry: RetryNonIdempotent},
	{Name: ActionAppRefresh, Object: "app", Summary: "Refresh read-only external object state without re-executing writes or waking the model", CLIUsage: "dorothy app refresh <connection> <operation> [--object <ref>] [--revision <rev>]", HTTPMethod: "POST", HTTPPath: "/v1/apps/{name}/ops/{op}/refresh", Mutating: false, Composable: true, Retry: RetryIdempotentRead},
	{Name: ActionAppWatch, Object: "app", Summary: "Register a deterministic version-anchored external wait (zero inference)", CLIUsage: "dorothy app watch add (--json-stdin | --file <path>)", HTTPMethod: "POST", HTTPPath: "/v1/apps/watches", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionAppWatchList, Object: "app", Summary: "List deterministic external capability waits and readback status", CLIUsage: "dorothy app watch list", HTTPMethod: "GET", HTTPPath: "/v1/apps/watches", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionAppEvent, Object: "app", Summary: "Deliver an external MCP notification, review/check event, or reconnect signal for deterministic readback", CLIUsage: "dorothy app event (--json-stdin | --file <path>)", HTTPMethod: "POST", HTTPPath: "/v1/apps/events", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionWorkflowPlan, Object: "workflow", Summary: "Validate and persist a multi-step (or single-step) workflow plan under Core DAG, depth, and budget guardrails", CLIUsage: "dorothy workflow plan (--json-stdin | --file <path>)", HTTPMethod: "POST", HTTPPath: "/v1/workflows", Mutating: true, Composable: true, Retry: RetryNonIdempotent},
	{Name: ActionWorkflowGet, Object: "workflow", Summary: "Read a persisted workflow plan by ID", CLIUsage: "dorothy workflow get --id <wf-id>", HTTPMethod: "GET", HTTPPath: "/v1/workflows/{id}", Mutating: false, Composable: true, Retry: RetryIdempotentRead},
	{Name: ActionWorkflowInspect, Object: "workflow", Summary: "Inspect full workflow trace, task attempts, main model invariance, and D158 boundary report", CLIUsage: "dorothy workflow inspect --id <wf-id>", HTTPMethod: "GET", HTTPPath: "/v1/workflows/{id}/inspect", Mutating: false, Composable: true, Retry: RetryIdempotentRead},
	{Name: ActionWorkflowDispatch, Object: "workflow", Summary: "Dispatch a ready workflow step as a delegated task fork (with optional isolated workcopy)", CLIUsage: "dorothy workflow dispatch --id <wf-id> --step <step-id>", HTTPMethod: "POST", HTTPPath: "/v1/workflows/{id}/dispatch", Mutating: true, Composable: true, Retry: RetryNonIdempotent},
	{Name: ActionWorkflowArtifactSubmit, Object: "workflow", Summary: "Submit a versioned step artifact/commit snapshot and automatically invalidate prior review approvals", CLIUsage: "dorothy workflow artifact submit --id <wf-id> --step <step-id>", HTTPMethod: "POST", HTTPPath: "/v1/workflows/{id}/artifacts", Mutating: true, Composable: true, Retry: RetryNonIdempotent},
	{Name: ActionWorkflowAcceptanceUpdate, Object: "workflow", Summary: "Update step acceptance criteria and automatically invalidate prior approvals bound to older criteria", CLIUsage: "dorothy workflow acceptance update --id <wf-id> --step <step-id>", HTTPMethod: "POST", HTTPPath: "/v1/workflows/{id}/acceptance", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionWorkflowReviewStart, Object: "workflow", Summary: "Fork a read-only independent review segment bound strictly to the current artifact version", CLIUsage: "dorothy workflow review start --id <wf-id> --step <step-id>", HTTPMethod: "POST", HTTPPath: "/v1/workflows/{id}/reviews", Mutating: true, Composable: true, Retry: RetryNonIdempotent},
	{Name: ActionWorkflowReviewVerdict, Object: "workflow", Summary: "Submit an independent review verdict (approved/changes_requested) and seal the review fork segment", CLIUsage: "dorothy workflow review verdict --id <wf-id> --step <step-id> --review <rev-id>", HTTPMethod: "POST", HTTPPath: "/v1/workflows/{id}/reviews/verdict", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionWorkflowRework, Object: "workflow", Summary: "Start a rework attempt on the same single ManagedTask card, invalidating prior approvals", CLIUsage: "dorothy workflow rework --id <wf-id> --step <step-id>", HTTPMethod: "POST", HTTPPath: "/v1/workflows/{id}/rework", Mutating: true, Composable: true, Retry: RetryNonIdempotent},
	{Name: ActionWorkflowAccept, Object: "workflow", Summary: "Accept the current reviewed artifact version and merge bounded handoff + residual risks into main", CLIUsage: "dorothy workflow accept --id <wf-id> --step <step-id>", HTTPMethod: "POST", HTTPPath: "/v1/workflows/{id}/accept", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionWorkflowDisconnect, Object: "workflow", Summary: "Record a mid-flight disconnect or unknown external write and seal old segment via core-checkpoint", CLIUsage: "dorothy workflow disconnect --id <wf-id> --step <step-id>", HTTPMethod: "POST", HTTPPath: "/v1/workflows/{id}/disconnect", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionWorkflowVerify, Object: "workflow", Summary: "Verify actual local working copy and unknown external write state before takeover", CLIUsage: "dorothy workflow verify --id <wf-id> --step <step-id>", HTTPMethod: "POST", HTTPPath: "/v1/workflows/{id}/verify", Mutating: true, Composable: true, Retry: RetryIdempotentWrite},
	{Name: ActionWorkflowTakeover, Object: "workflow", Summary: "Perform Dot-judged cross-harness forked takeover on the same ManagedTask card without changing main model", CLIUsage: "dorothy workflow takeover --id <wf-id> --step <step-id>", HTTPMethod: "POST", HTTPPath: "/v1/workflows/{id}/takeover", Mutating: true, Composable: false, Retry: RetryNonIdempotent},
	{Name: ActionWorkflowMasterTakeover, Object: "workflow", Summary: "Master directly takes over an active workflow step fork segment with version fencing", CLIUsage: "dorothy workflow master takeover --id <wf-id> --step <step-id>", HTTPMethod: "POST", HTTPPath: "/v1/workflows/{id}/master/takeover", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionWorkflowMasterPrompt, Object: "workflow", Summary: "Master injects a verbatim SpeakerMaster prompt into a taken-over workflow step fork segment", CLIUsage: "dorothy workflow master prompt --id <wf-id> --step <step-id>", HTTPMethod: "POST", HTTPPath: "/v1/workflows/{id}/master/prompt", Mutating: true, Composable: false, Retry: RetryNonIdempotent},
	{Name: ActionWorkflowMasterRelease, Object: "workflow", Summary: "Master releases a taken-over workflow step fork segment back to Dot, syncing updated requirements", CLIUsage: "dorothy workflow master release --id <wf-id> --step <step-id>", HTTPMethod: "POST", HTTPPath: "/v1/workflows/{id}/master/release", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionWorkflowCancel, Object: "workflow", Summary: "Cancel a parent workflow, stopping all subsequent child dispatches while optionally preserving completed branches", CLIUsage: "dorothy workflow cancel --id <wf-id>", HTTPMethod: "POST", HTTPPath: "/v1/workflows/{id}/cancel", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionViewBind, Object: "view", Summary: "Bind a current-turn DeepUI block to an already-verified read-only task execution result (single-use)", CLIUsage: "dorothy view bind --execution <run-id> --step <step-id> --block <block-id> --fields <f1,f2,...> [--segment <seg-id>] [--turn <turn-id>]", HTTPMethod: "POST", HTTPPath: "/v1/views/bind", Mutating: false, Composable: false, Retry: RetryNonIdempotent},
	{Name: ActionViewRefresh, Object: "view", Summary: "Refresh a verified bound GeneratedView on demand via ephemeral read-only temporary reflex (0 model turns)", CLIUsage: "dorothy view refresh --id <def-id> [--request-id <req-id>] [--segment <seg-id>] [--generation <n>] [--attempt-epoch <n>]", HTTPMethod: "POST", HTTPPath: "/v1/views/{id}/refresh", Mutating: false, Composable: false, Retry: RetryIdempotentRead},
	{Name: ActionViewPin, Object: "view_pin", Summary: "Pin a confirmed Generated View entry in a workspace without creating any schedule or reflex rule", CLIUsage: "dorothy view pin --workspace <ws> --def <def-id> [--label <name>]", HTTPMethod: "POST", HTTPPath: "/v1/views/pins", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionViewUnpin, Object: "view_pin", Summary: "Remove a pinned Generated View shortcut without deleting historical messages or reflex rules", CLIUsage: "dorothy view unpin --workspace <ws> --pin <pin-id> [--expected-version <v>]", HTTPMethod: "POST", HTTPPath: "/v1/views/pins/{id}/unpin", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionViewPinList, Object: "view_pin", Summary: "Inspect locally visible pinned Generated View entries in a workspace with zero query execution", CLIUsage: "dorothy view pin list --workspace <ws>", HTTPMethod: "GET", HTTPPath: "/v1/views/pins", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
	{Name: ActionViewPinRename, Object: "view_pin", Summary: "Rename a pinned Generated View entry with optimistic version check", CLIUsage: "dorothy view pin rename --workspace <ws> --pin <pin-id> --label <name> --expected-version <v>", HTTPMethod: "POST", HTTPPath: "/v1/views/pins/{id}/rename", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionViewPinReorder, Object: "view_pin", Summary: "Reorder pinned Generated View entries within one workspace", CLIUsage: "dorothy view pin reorder --workspace <ws> (--json-stdin | --file <path>)", HTTPMethod: "POST", HTTPPath: "/v1/views/pins/reorder", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionViewPinReopen, Object: "view_pin", Summary: "Reopen a pinned Generated View from its saved immutable snapshot with zero queries or model turns", CLIUsage: "dorothy view pin reopen --workspace <ws> --pin <pin-id>", HTTPMethod: "GET", HTTPPath: "/v1/views/pins/{id}/reopen", Mutating: false, Composable: true, Retry: RetryIdempotentRead},
	{Name: ActionViewPinCleanup, Object: "view_pin", Summary: "Clean unreferenced orphan Generated View revisions and snapshots while protecting history and pinned refs", CLIUsage: "dorothy view pin cleanup [--workspace <ws>]", HTTPMethod: "POST", HTTPPath: "/v1/views/pins/cleanup", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionViewReflexPropose, Object: "view_reflex", Summary: "Extract replayable read-only task query steps from a verified view/query into an isolated ReflexCandidate with review diff", CLIUsage: "dorothy view reflex propose (--json-stdin | --file <path>)", HTTPMethod: "POST", HTTPPath: "/v1/views/reflex/propose", Mutating: true, Composable: false, Retry: RetryNonIdempotent},
	{Name: ActionViewReflexEnable, Object: "view_reflex", Summary: "Enable a reviewed Generated View reflex candidate after verifying candidate digest and independent owner authorization", CLIUsage: "dorothy view reflex enable (--json-stdin | --file <path>)", HTTPMethod: "POST", HTTPPath: "/v1/views/reflex/enable", Mutating: true, Composable: false, Retry: RetryNonIdempotent},
	{Name: ActionViewReflexReject, Object: "view_reflex", Summary: "Decline a proposed Generated View reflex candidate with zero notifications, writes, or dedup consumption", CLIUsage: "dorothy view reflex reject (--json-stdin | --file <path>)", HTTPMethod: "POST", HTTPPath: "/v1/views/reflex/reject", Mutating: true, Composable: false, Retry: RetryIdempotentWrite},
	{Name: ActionViewReflexDiscover, Object: "view_reflex", Summary: "Discover persistent reflex rules (including unpinned/orphan-entry rules) with non-granting pin links and read-only latest runs", CLIUsage: "dorothy view reflex discover [--workspace <ws>] [--def <def-id>]", HTTPMethod: "GET", HTTPPath: "/v1/views/reflex/discover", Mutating: false, Composable: true, Retry: RetryIdempotentRead, ResultLimit: 200},
}

func BuiltinActionSpecs() []ActionSpec {
	out := make([]ActionSpec, len(builtinActions))
	copy(out, builtinActions)
	return out
}

func LookupActionSpec(name ActionName) (ActionSpec, bool) {
	for _, spec := range builtinActions {
		if spec.Name == name {
			return spec, true
		}
	}
	return ActionSpec{}, false
}

type CallerKind string

const (
	CallerOwnerClient    CallerKind = "owner_client"
	CallerLocalCLI       CallerKind = "local_cli"
	CallerSegmentAttempt CallerKind = "segment_attempt"
	CallerAppView        CallerKind = "app_view"
	CallerReflexRule     CallerKind = "reflex_rule"
)

// SegmentRole encodes the four D159 default scope templates on the Segment DAG.
type SegmentRole string

const (
	SegmentRoleMain   SegmentRole = "main"
	SegmentRoleBranch SegmentRole = "branch"
	SegmentRoleTask   SegmentRole = "task"
	SegmentRoleDream  SegmentRole = "dream"
)

type MemoryAccess string

const (
	MemoryAccessFull          MemoryAccess = "full"
	MemoryAccessProject       MemoryAccess = "project"
	MemoryAccessReadOnly      MemoryAccess = "read_only"
	MemoryAccessCandidateOnly MemoryAccess = "candidate_only"
)

func memoryAccessRank(m MemoryAccess) int {
	switch m {
	case MemoryAccessFull:
		return 3
	case MemoryAccessProject:
		return 2
	case MemoryAccessCandidateOnly:
		return 1
	default:
		return 0
	}
}

// SegmentScope binds the maximum authority granted to a segment node (D133, D159).
type SegmentScope struct {
	Role             SegmentRole  `json:"role"`
	Workspace        string       `json:"workspace,omitempty"`
	RestrictProjects bool         `json:"restrict_projects,omitempty"`
	AllowedProjects  []string     `json:"allowed_projects,omitempty"`
	TaskID           string       `json:"task_id,omitempty"`
	ParentSegmentID  string       `json:"parent_segment_id,omitempty"`
	Memory           MemoryAccess `json:"memory"`
	AllowedActions   []ActionName `json:"allowed_actions,omitempty"`
	AllowFork        bool         `json:"allow_fork"`
	AllowConfigWrite bool         `json:"allow_config_write"`
}

// IsProjectRestricted reports whether this segment scope is confined to AllowedProjects
// (even when AllowedProjects is empty after a disjoint child-scope attenuation).
func (s SegmentScope) IsProjectRestricted() bool {
	return s.RestrictProjects || len(s.AllowedProjects) > 0
}

// AllowsProject checks whether targetWorkspace is permitted by this scope.
func (s SegmentScope) AllowsProject(targetWorkspace string) bool {
	if !s.IsProjectRestricted() {
		return true
	}
	ws := strings.TrimSpace(targetWorkspace)
	return ws != "" && slices.Contains(s.AllowedProjects, ws)
}

func DefaultSegmentScope(role SegmentRole, workspace, taskID string) SegmentScope {
	ws := strings.TrimSpace(workspace)
	var projects []string
	restrictProjects := role == SegmentRoleBranch || role == SegmentRoleTask
	if ws != "" && role != SegmentRoleMain {
		projects = []string{ws}
	}
	switch role {
	case SegmentRoleMain:
		return SegmentScope{
			Role: SegmentRoleMain, Workspace: ws, Memory: MemoryAccessFull, AllowFork: true,
			AllowedActions: []ActionName{
				ActionList, ActionStatusGet, ActionAgentList,
				ActionConfigList, ActionConfigDescribe, ActionConfigGet, ActionConfigHistory,
				ActionHarnessList, ActionHarnessStatus, ActionHarnessPolicyGet,
				ActionHistoryRecent, ActionHistorySearch, ActionHistoryGet,
				ActionAgreementList, ActionAgreementAdd, ActionAgreementRemove,
				ActionCognitionList, ActionCognitionHistory, ActionCognitionAdd, ActionCognitionUpdate, ActionCognitionRemove,
				ActionReminderList, ActionReminderAdd, ActionReminderPause, ActionReminderResume, ActionReminderDelete, ActionReminderTriggers, ActionReminderAck,
				ActionWorkspaceList, ActionWorkspaceGet, ActionWorkspaceResolve,
				ActionBranchList, ActionNotificationList,
				ActionTaskList, ActionTaskCreate, ActionTaskGet, ActionTaskUpdate, ActionTaskReport, ActionTaskComplete, ActionTaskCancel, ActionTaskAttempts, ActionTaskRetry, ActionTaskTakeover, ActionTaskVerify,
				ActionBrowserAction,
				ActionSegmentList, ActionSegmentTree, ActionSegmentRead, ActionSegmentFork,
				ActionSegmentSteer, ActionSegmentPause, ActionSegmentResume, ActionSegmentCancel,
				ActionSegmentSeal, ActionSegmentMerge, ActionSegmentRotate,
				ActionDreamTrigger,
				ActionReflexList, ActionReflexRuns, ActionReflexTestRun, ActionReflexCandidateList, ActionReflexCandidateAdd,
				ActionAppList, ActionAppProbe, ActionAppInvoke, ActionAppRefresh, ActionAppWatchList,
				ActionWorkflowPlan, ActionWorkflowGet, ActionWorkflowInspect, ActionWorkflowDispatch,
				ActionWorkflowArtifactSubmit, ActionWorkflowAcceptanceUpdate, ActionWorkflowReviewStart,
				ActionWorkflowReviewVerdict, ActionWorkflowRework, ActionWorkflowAccept,
				ActionWorkflowDisconnect, ActionWorkflowVerify, ActionWorkflowTakeover, ActionWorkflowCancel,
				ActionViewBind, ActionViewRefresh,
				ActionViewPinList, ActionViewPinReopen,
				ActionViewReflexPropose, ActionViewReflexDiscover,
			},
		}
	case SegmentRoleBranch:
		return SegmentScope{
			Role: SegmentRoleBranch, Workspace: ws, RestrictProjects: restrictProjects, AllowedProjects: projects, Memory: MemoryAccessProject, AllowFork: true,
			AllowedActions: []ActionName{
				ActionList, ActionStatusGet,
				ActionConfigList, ActionConfigDescribe, ActionConfigGet,
				ActionHarnessList, ActionHarnessStatus, ActionHarnessPolicyGet,
				ActionHistoryRecent, ActionHistorySearch, ActionHistoryGet,
				ActionAgreementList,
				ActionCognitionList, ActionCognitionHistory, ActionCognitionAdd, ActionCognitionUpdate,
				ActionReminderList, ActionReminderAdd, ActionReminderPause, ActionReminderResume, ActionReminderTriggers, ActionReminderAck,
				ActionWorkspaceList, ActionWorkspaceGet, ActionBranchList,
				ActionTaskList, ActionTaskCreate, ActionTaskGet, ActionTaskUpdate, ActionTaskReport, ActionTaskComplete, ActionTaskAttempts,
				ActionBrowserAction,
				ActionSegmentList, ActionSegmentTree, ActionSegmentRead, ActionSegmentFork,
				ActionSegmentSteer, ActionSegmentPause, ActionSegmentResume, ActionSegmentCancel,
				ActionSegmentSeal, ActionSegmentMerge, ActionSegmentRotate,
				ActionReflexCandidateAdd,
				ActionAppList, ActionAppProbe, ActionAppInvoke, ActionAppRefresh, ActionAppWatchList,
				ActionWorkflowPlan, ActionWorkflowGet, ActionWorkflowInspect, ActionWorkflowDispatch,
				ActionWorkflowArtifactSubmit, ActionWorkflowAcceptanceUpdate, ActionWorkflowReviewStart,
				ActionWorkflowReviewVerdict, ActionWorkflowRework, ActionWorkflowAccept,
				ActionWorkflowVerify, ActionWorkflowTakeover, ActionWorkflowCancel,
				ActionViewBind, ActionViewRefresh,
				ActionViewPinList, ActionViewPinReopen,
			},
		}
	case SegmentRoleTask:
		return SegmentScope{
			Role: SegmentRoleTask, Workspace: ws, RestrictProjects: restrictProjects, AllowedProjects: projects, TaskID: strings.TrimSpace(taskID),
			Memory: MemoryAccessReadOnly, AllowFork: false,
			AllowedActions: []ActionName{
				ActionList, ActionStatusGet,
				ActionHistoryRecent, ActionHistorySearch, ActionHistoryGet,
				ActionAgreementList, ActionCognitionList,
				ActionWorkspaceGet,
				ActionTaskList, ActionTaskGet, ActionTaskReport, ActionTaskAttempts,
				ActionSegmentRead, ActionSegmentSeal,
				ActionReflexCandidateAdd,
				ActionAppList,
				ActionWorkflowGet, ActionWorkflowInspect, ActionWorkflowArtifactSubmit, ActionWorkflowReviewVerdict,
			},
		}
	case SegmentRoleDream:
		return SegmentScope{
			Role: SegmentRoleDream, Workspace: ws, Memory: MemoryAccessCandidateOnly, AllowFork: false,
			AllowedActions: []ActionName{
				ActionList,
				ActionHistoryRecent, ActionHistorySearch, ActionHistoryGet,
				ActionAgreementList, ActionCognitionList, ActionCognitionHistory,
				ActionSegmentList, ActionSegmentRead,
				ActionDreamCandidate,
				ActionReflexCandidateAdd,
			},
		}
	default:
		return SegmentScope{Role: role, Memory: MemoryAccessReadOnly, AllowedActions: []ActionName{ActionList}}
	}
}

// AttenuateSegmentScope derives a child scope that cannot exceed parent on any axis (D133, D159).
func AttenuateSegmentScope(parent, requested SegmentScope, parentSegmentID string) SegmentScope {
	out := requested
	out.ParentSegmentID = strings.TrimSpace(parentSegmentID)
	if memoryAccessRank(out.Memory) > memoryAccessRank(parent.Memory) {
		out.Memory = parent.Memory
	}
	if !parent.AllowFork {
		out.AllowFork = false
	}
	if !parent.AllowConfigWrite {
		out.AllowConfigWrite = false
	}
	if parent.TaskID != "" {
		out.TaskID = parent.TaskID
	}
	if parent.IsProjectRestricted() {
		out.RestrictProjects = true
		if !requested.RestrictProjects && len(requested.AllowedProjects) == 0 {
			if out.Workspace != "" {
				if slices.Contains(parent.AllowedProjects, out.Workspace) {
					out.AllowedProjects = []string{out.Workspace}
				} else {
					out.AllowedProjects = nil
				}
			} else {
				out.AllowedProjects = slices.Clone(parent.AllowedProjects)
			}
		} else {
			inter := make([]string, 0, len(out.AllowedProjects))
			for _, p := range out.AllowedProjects {
				if slices.Contains(parent.AllowedProjects, p) {
					inter = append(inter, p)
				}
			}
			out.AllowedProjects = inter
		}
		if out.Workspace != "" && !slices.Contains(out.AllowedProjects, out.Workspace) {
			out.Workspace = ""
		}
	} else if len(out.AllowedProjects) > 0 {
		out.RestrictProjects = true
	}
	interActions := make([]ActionName, 0, len(out.AllowedActions))
	for _, act := range out.AllowedActions {
		if slices.Contains(parent.AllowedActions, act) {
			interActions = append(interActions, act)
		}
	}
	out.AllowedActions = interActions
	return out
}

// CallerIdentity represents the verified server-side identity executing an action.
type CallerIdentity struct {
	Kind           CallerKind   `json:"kind"`
	ID             string       `json:"id"`
	GrantID        string       `json:"grant_id,omitempty"`
	SegmentID      string       `json:"segment_id,omitempty"`
	AttemptID      string       `json:"attempt_id,omitempty"`
	Scope          SegmentScope `json:"scope,omitempty"`
	AllowedActions []ActionName `json:"allowed_actions,omitempty"`
	AllowedObjects []string     `json:"allowed_objects,omitempty"`
	Workspace      string       `json:"workspace,omitempty"`
}

func (c CallerIdentity) SourceLabel() string {
	switch c.Kind {
	case CallerOwnerClient:
		if c.ID != "" {
			return c.ID
		}
		return "owner"
	case CallerLocalCLI:
		return "cli"
	case CallerSegmentAttempt:
		return "segment:" + c.SegmentID + "/" + c.AttemptID
	case CallerAppView:
		return "view:" + c.ID
	case CallerReflexRule:
		return "reflex:" + c.ID
	default:
		return string(c.Kind)
	}
}

// ConfigView exposes configuration safely without secret environment values (D104, V2-43).
type ConfigView struct {
	Version             int64                     `json:"version,omitempty"`
	BranchRef           string                    `json:"branch_ref,omitempty"`
	WorkspaceDir        string                    `json:"workspace_dir"`
	Harness             HarnessKind               `json:"harness"`
	Model               string                    `json:"model,omitempty"`
	Effort              string                    `json:"effort,omitempty"`
	Saved               *HarnessSelectionView     `json:"saved,omitempty"`
	Pending             *HarnessSelectionView     `json:"pending,omitempty"`
	Actual              *HarnessSelectionView     `json:"actual,omitempty"`
	WaitingReason       string                    `json:"waiting_reason,omitempty"`
	MagpieURL           string                    `json:"magpie_url,omitempty"`
	MagpieKeyEnv        string                    `json:"magpie_key_env,omitempty"`
	ExtraEnvKeys        []string                  `json:"extra_env_keys,omitempty"`
	SecretsConfigured   []SecretStatusView        `json:"secrets_configured,omitempty"`
	CustomAgents        []RedactedCustomAgentView `json:"custom_agents,omitempty"`
	HarnessPolicies     map[string]HarnessPolicy  `json:"harness_policies,omitempty"`
	Theme               string                    `json:"theme"`
	Address             string                    `json:"address"`
	Persona             string                    `json:"persona,omitempty"`
	FontSize            int                       `json:"font_size"`
	FontFamily          string                    `json:"font_family,omitempty"`
	ShowThought         bool                      `json:"show_thought"`
	SystemNotifications bool                      `json:"system_notifications"`
	EnableDeepUI        bool                      `json:"enable_deep_ui"`
	Standalone          bool                      `json:"standalone"`
	ModelAvailable      bool                      `json:"model_available"`
	NeedsRotation       bool                      `json:"needs_rotation"`
}

func RedactConfigView(cfg AppConfig, standalone, modelAvailable, needsRotation bool) ConfigView {
	var keys []string
	var secrets []SecretStatusView
	if len(cfg.Harness.ExtraEnv) > 0 {
		keys = make([]string, 0, len(cfg.Harness.ExtraEnv))
		for k := range cfg.Harness.ExtraEnv {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			secrets = append(secrets, SecretStatusView{
				Scope:      "harness.extra_env",
				Key:        k,
				Configured: strings.TrimSpace(cfg.Harness.ExtraEnv[k]) != "",
				Redacted:   true,
			})
		}
	}
	if strings.TrimSpace(cfg.Harness.MagpieKeyEnv) != "" {
		secrets = append(secrets, SecretStatusView{
			Scope:      "harness.magpie_key_env",
			Key:        strings.TrimSpace(cfg.Harness.MagpieKeyEnv),
			Configured: true,
			Redacted:   true,
		})
	}
	var customViews []RedactedCustomAgentView
	if len(cfg.CustomAgents) > 0 {
		customViews = make([]RedactedCustomAgentView, 0, len(cfg.CustomAgents))
		for _, ca := range cfg.CustomAgents {
			var envKeys []string
			if len(ca.Env) > 0 {
				envKeys = make([]string, 0, len(ca.Env))
				for k := range ca.Env {
					envKeys = append(envKeys, k)
				}
				slices.Sort(envKeys)
				for _, k := range envKeys {
					secrets = append(secrets, SecretStatusView{
						Scope:      "custom_agent:" + ca.ID + ".env",
						Key:        k,
						Configured: strings.TrimSpace(ca.Env[k]) != "",
						Redacted:   true,
					})
				}
			}
			customViews = append(customViews, RedactedCustomAgentView{
				ID:      ca.ID,
				Name:    ca.Name,
				Command: ca.Command,
				Args:    slices.Clone(ca.Args),
				EnvKeys: envKeys,
			})
		}
	}
	return ConfigView{
		WorkspaceDir: cfg.WorkspaceDir,
		Harness:      cfg.Harness.Kind,
		Model:        cfg.Harness.Model,
		Effort:       cfg.Harness.Effort,
		Saved: &HarnessSelectionView{
			Harness: cfg.Harness.Kind,
			Model:   cfg.Harness.Model,
			Effort:  cfg.Harness.Effort,
		},
		MagpieURL:           cfg.Harness.MagpieURL,
		MagpieKeyEnv:        cfg.Harness.MagpieKeyEnv,
		ExtraEnvKeys:        keys,
		SecretsConfigured:   secrets,
		CustomAgents:        customViews,
		HarnessPolicies:     CloneHarnessPolicies(cfg.HarnessPolicies),
		Theme:               cfg.Theme,
		Address:             cfg.Address,
		Persona:             cfg.Persona,
		FontSize:            cfg.FontSize,
		FontFamily:          cfg.FontFamily,
		ShowThought:         cfg.ShowThought,
		SystemNotifications: cfg.SystemNotifications,
		EnableDeepUI:        cfg.EnableDeepUI,
		Standalone:          standalone,
		ModelAvailable:      modelAvailable,
		NeedsRotation:       needsRotation,
	}
}

type ConfigSetRequest struct {
	ExpectedVersion     *int64       `json:"expected_version,omitempty"`
	Theme               *string      `json:"theme,omitempty"`
	Address             *string      `json:"address,omitempty"`
	Persona             *string      `json:"persona,omitempty"`
	FontSize            *int         `json:"font_size,omitempty"`
	FontFamily          *string      `json:"font_family,omitempty"`
	ShowThought         *bool        `json:"show_thought,omitempty"`
	SystemNotifications *bool        `json:"system_notifications,omitempty"`
	EnableDeepUI        *bool        `json:"enable_deep_ui,omitempty"`
	Harness             *HarnessKind `json:"harness,omitempty"`
	Model               *string      `json:"model,omitempty"`
	Effort              *string      `json:"effort,omitempty"`
	WorkspaceDir        *string      `json:"workspace_dir,omitempty"`
}

type ManagedTask struct {
	// The first verified completion of this run survives later edits to the task.
	CompletionVersion   int       `json:"completion_version,omitempty"`
	CompletedAt         time.Time `json:"completed_at,omitzero"`
	CompletionAttemptID string    `json:"completion_attempt_id,omitempty"`

	ID                 string                      `json:"id"`
	Kind               TaskKind                    `json:"kind,omitempty"`
	Workspace          string                      `json:"workspace"`
	ParentTaskID       string                      `json:"parent_task_id,omitempty"`
	BranchRef          string                      `json:"branch_ref,omitempty"`
	SegmentID          string                      `json:"segment_id,omitempty"`
	WorktreePath       string                      `json:"worktree_path,omitempty"`
	AnchorMasterMsgID  string                      `json:"anchor_master_msg_id,omitempty"`
	AcceptanceCriteria []string                    `json:"acceptance_criteria,omitempty"`
	PreferredModel     string                      `json:"preferred_model,omitempty"`
	PinnedModelOnly    bool                        `json:"pinned_model_only,omitempty"`
	ModelConstraints   *ModelInvocationConstraints `json:"model_constraints,omitempty"`
	ExternalRef        *ExternalTaskRef            `json:"external_ref,omitempty"`
	ActiveAttemptID    string                      `json:"active_attempt_id,omitempty"`
	ActiveEpoch        uint64                      `json:"active_epoch,omitempty"`
	AttemptCount       int                         `json:"attempt_count,omitempty"`
	CumulativeRetries  int                         `json:"cumulative_retries,omitempty"`
	Harness            HarnessKind                 `json:"harness,omitempty"`
	Model              string                      `json:"model,omitempty"`
	HandoffRef         string                      `json:"handoff_ref,omitempty"`
	Title              string                      `json:"title"`
	Status             string                      `json:"status"`
	WaitingReason      string                      `json:"waiting_reason,omitempty"`
	FailureReason      string                      `json:"failure_reason,omitempty"`
	ProgressNote       string                      `json:"progress_note,omitempty"`
	Evidence           string                      `json:"evidence,omitempty"`
	NeedsVerification  bool                        `json:"needs_verification,omitempty"`
	VerificationReason string                      `json:"verification_reason,omitempty"`
	Cancelling         bool                        `json:"cancelling,omitempty"`
	CompletionNotified bool                        `json:"completion_notified,omitempty"`
	ReusedArtifacts    []string                    `json:"reused_artifacts,omitempty"`
	FailedCombos       []FailedComboRecord         `json:"failed_combos,omitempty"`
	PendingOps         []PendingExternalOp         `json:"pending_ops,omitempty"`
	StaleReceipts      []StaleReceiptRecord        `json:"stale_receipts,omitempty"`
	AvailableActions   []string                    `json:"available_actions,omitempty"`
	UpdatedBy          string                      `json:"updated_by,omitempty"`
	Version            int                         `json:"version"`
	Metadata           map[string]string           `json:"metadata,omitempty"`
	CreatedAt          time.Time                   `json:"created_at,omitempty"`
	UpdatedAt          time.Time                   `json:"updated_at"`
}

type TaskListRequest struct {
	Workspace string `json:"workspace,omitempty"`
	Status    string `json:"status,omitempty"`
	Cursor    string `json:"cursor,omitempty"`
	Page      int    `json:"page,omitempty"`
	PageSize  int    `json:"page_size,omitempty"`
}

type TaskListResponse struct {
	Items      []ManagedTask `json:"items"`
	Page       int           `json:"page"`
	PageSize   int           `json:"page_size"`
	NextCursor string        `json:"next_cursor,omitempty"`
	Total      int           `json:"total"`
	HasMore    bool          `json:"has_more"`
}

type TaskReportRequest struct {
	ProgressNote    string `json:"progress_note"`
	Evidence        string `json:"evidence,omitempty"`
	ExpectedVersion *int   `json:"expected_version,omitempty"`
}

type DreamCandidateRequest struct {
	Kind   string `json:"kind"`
	Text   string `json:"text"`
	Reason string `json:"reason,omitempty"`
}

// SameAccountBoundaryReport discloses same-OS-user file visibility limits (D134, V2-70).
type SameAccountBoundaryReport struct {
	DiscoveryPath   string `json:"discovery_path,omitempty"`
	FileMode        string `json:"file_mode,omitempty"`
	SameUIDReadable bool   `json:"same_uid_readable"`
	OSLevelSandbox  bool   `json:"os_level_sandbox"`
	BoundaryNote    string `json:"boundary_note"`
}

type ActionCatalogResponse struct {
	Caller              CallerIdentity            `json:"caller"`
	Actions             []ActionSpec              `json:"actions"`
	SameAccountBoundary SameAccountBoundaryReport `json:"same_account_boundary"`
}

type ActionInvokeRequest struct {
	ID              string          `json:"id,omitempty"`
	ClientID        string          `json:"client_id,omitempty"`
	RequestID       string          `json:"request_id,omitempty"`
	ExpectedVersion *int64          `json:"expected_version,omitempty"`
	Action          ActionName      `json:"action"`
	TargetID        string          `json:"target_id,omitempty"`
	Workspace       string          `json:"workspace,omitempty"`
	ClaimedCaller   string          `json:"claimed_caller,omitempty"`
	ClaimedSegment  string          `json:"claimed_segment,omitempty"`
	Params          json.RawMessage `json:"params,omitempty"`
}

type ActionInvokeResponse struct {
	ID        string     `json:"id,omitempty"`
	Action    ActionName `json:"action"`
	Source    string     `json:"source"`
	Changed   bool       `json:"changed"`
	Replayed  bool       `json:"replayed,omitempty"`
	Effective string     `json:"effective,omitempty"`
	Data      any        `json:"data,omitempty"`
}

type ActionStepResult struct {
	ID             string     `json:"id,omitempty"`
	Action         ActionName `json:"action"`
	OK             bool       `json:"ok"`
	Skipped        bool       `json:"skipped,omitempty"`
	Status         string     `json:"status,omitempty"`
	Source         string     `json:"source,omitempty"`
	Changed        bool       `json:"changed,omitempty"`
	Data           any        `json:"data,omitempty"`
	WriteIntentKey string     `json:"write_intent_key,omitempty"`
	Retryable      bool       `json:"retryable,omitempty"`
	ErrorCode      string     `json:"error_code,omitempty"`
	Error          string     `json:"error,omitempty"`
	SkipReason     string     `json:"skip_reason,omitempty"`
}
