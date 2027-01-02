package model

import (
	"fmt"
	"strings"
	"time"
)

// PRVerificationState tracks the explicit lifecycle and verification state of a
// durable PR tracking rule (Issue #33, P4-02, V4-02, D150).
type PRVerificationState string

const (
	PRVerifyFinished          PRVerificationState = "finished"
	PRVerifyWatching          PRVerificationState = "watching"
	PRVerifyConfirmed         PRVerificationState = "confirmed"
	PRVerifyBackoffWaiting    PRVerificationState = "backoff_waiting"
	PRVerifyNeedsVerification PRVerificationState = "needs_verification"
	PRVerifyFailed            PRVerificationState = "failed"
	PRVerifyNeedsModel        PRVerificationState = "needs_model"
	PRVerifyNotified          PRVerificationState = "notified"
	PRVerifyPaused            PRVerificationState = "paused"
	PRVerifyRevoked           PRVerificationState = "revoked"
)

// PRRealTestStatus encodes the D158 verification boundary between simulated replay
// fixtures and real-machine/live read-only external tool queries.
type PRRealTestStatus string

const (
	PRRealTestPending  PRRealTestStatus = "待实测"
	PRRealTestVerified PRRealTestStatus = "verified"
)

// PRVerificationBoundary explicitly documents the separation between sanitized
// deterministic replay fixtures used during development and live read-only
// GitHub CLI/MCP queries (D158, Issue #33).
type PRVerificationBoundary struct {
	LiveReadOnlyQuery          PRRealTestStatus `json:"live_readonly_query"`
	SimulatedReplayUsed        bool             `json:"simulated_replay_used"`
	ExternalLoginManagedByTool bool             `json:"external_login_managed_by_tool"`
	RealRequestBoundary        string           `json:"real_request_boundary"`
	SimulatedEventBoundary     string           `json:"simulated_event_boundary"`
	CapabilityKind             CapabilityKind   `json:"capability_kind,omitempty"`
	CapabilityConnection       string           `json:"capability_connection,omitempty"`
	CapabilityOperation        string           `json:"capability_operation,omitempty"`
}

// PRPermissionBoundary records the enforced read-only + notify-only security boundary
// of a PR tracking rule: a PR notification rule NEVER holds comment, push, or merge permission.
type PRPermissionBoundary struct {
	ReadOnlyCapability bool         `json:"read_only_capability"`
	AllowNotify        bool         `json:"allow_notify"`
	AllowWrite         bool         `json:"allow_write"`
	AllowComment       bool         `json:"allow_comment"`
	AllowPush          bool         `json:"allow_push"`
	AllowMerge         bool         `json:"allow_merge"`
	AllowedActions     []ActionName `json:"allowed_actions,omitempty"`
	DeniedCapabilities []string     `json:"denied_capabilities,omitempty"`
}

// PRReviewRecord captures one structured review or commentary item returned by a
// read-only GitHub CLI/MCP snapshot or sanitized replay fixture.
type PRReviewRecord struct {
	ID          string     `json:"id,omitempty"`
	Revision    string     `json:"revision,omitempty"`
	Reviewer    string     `json:"reviewer"`
	State       string     `json:"state"`
	CommitSHA   string     `json:"commit_sha,omitempty"`
	Body        string     `json:"body,omitempty"`
	BodyFenced  string     `json:"body_fenced,omitempty"`
	Ambiguous   bool       `json:"ambiguous,omitempty"`
	EvidenceURL string     `json:"evidence_url,omitempty"`
	SubmittedAt *time.Time `json:"submitted_at,omitempty"`
}

// PRCheckRecord captures one structured check run or status context bound to a PR commit.
type PRCheckRecord struct {
	Name        string `json:"name"`
	Status      string `json:"status"`
	CommitSHA   string `json:"commit_sha,omitempty"`
	EvidenceURL string `json:"evidence_url,omitempty"`
}

// PRSnapshot is the tool-agnostic read-only PR state snapshot parsed from either
// GitHub CLI (`gh pr view --json ...`), GitHub MCP, or a sanitized replay fixture.
type PRSnapshot struct {
	Repo              string                 `json:"repo"`
	PRNumber          int                    `json:"pr_number"`
	Title             string                 `json:"title,omitempty"`
	State             string                 `json:"state,omitempty"`
	HeadSHA           string                 `json:"head_sha"`
	CommitSeq         int64                  `json:"commit_seq,omitempty"`
	DirectEvidenceURL string                 `json:"direct_evidence_url,omitempty"`
	CommitEvidenceURL string                 `json:"commit_evidence_url,omitempty"`
	Approvals         map[string]string      `json:"approvals,omitempty"`
	Checks            map[string]string      `json:"checks,omitempty"`
	ChecksDetailed    []PRCheckRecord        `json:"checks_detailed,omitempty"`
	Reviews           []PRReviewRecord       `json:"reviews,omitempty"`
	StaleReviews      []PRReviewRecord       `json:"stale_reviews,omitempty"`
	AmbiguousComments []PRReviewRecord       `json:"ambiguous_comments,omitempty"`
	MissingFields     []string               `json:"missing_fields,omitempty"`
	Source            string                 `json:"source,omitempty"`
	ConfirmedAt       *time.Time             `json:"confirmed_at,omitempty"`
	CapabilityState   CapabilityResultState  `json:"capability_state,omitempty"`
	Confirmation      CapabilityConfirmation `json:"confirmation,omitempty"`
}

// PRBackoffPolicy configures bounded exponential backoff when the external GitHub
// CLI/MCP tool disconnects or fails transiently.
type PRBackoffPolicy struct {
	BaseDelayMS int     `json:"base_delay_ms,omitempty"`
	Factor      float64 `json:"factor,omitempty"`
	MaxDelayMS  int     `json:"max_delay_ms,omitempty"`
	MaxAttempts int     `json:"max_attempts,omitempty"`
}

// Normalize returns a bounded PRBackoffPolicy with safe non-zero defaults.
func (p PRBackoffPolicy) Normalize() PRBackoffPolicy {
	out := p
	if out.BaseDelayMS <= 0 {
		out.BaseDelayMS = 5000
		if out.MaxDelayMS > 0 && out.MaxDelayMS < out.BaseDelayMS {
			out.BaseDelayMS = out.MaxDelayMS
		}
	}
	if out.Factor < 1.0 {
		out.Factor = 2.0
	}
	if out.Factor > 4.0 {
		out.Factor = 4.0
	}
	if out.MaxDelayMS <= 0 {
		out.MaxDelayMS = 60000
	}
	if out.MaxDelayMS < out.BaseDelayMS {
		out.MaxDelayMS = out.BaseDelayMS
	}
	if out.MaxAttempts <= 0 {
		out.MaxAttempts = 3
	}
	if out.MaxAttempts > 10 {
		out.MaxAttempts = 10
	}
	return out
}

// PRReviewAnalysis permits disclosing the matched review text to one named
// model. It does not authorize code changes, external replies, or approvals.
type PRReviewAnalysis struct {
	Harness HarnessKind `json:"harness"`
	Model   string      `json:"model"`
}

// PRTrackingSpec configures a one-shot PR query or persistent PR tracking rule.
type PRTrackingSpec struct {
	PollInterval          string                     `json:"poll_interval,omitempty"`
	ReviewAnalysis        *PRReviewAnalysis          `json:"review_analysis,omitempty"`
	Name                  string                     `json:"name,omitempty"`
	Description           string                     `json:"description,omitempty"`
	Workspace             string                     `json:"workspace,omitempty"`
	Recipient             string                     `json:"recipient,omitempty"`
	Repo                  string                     `json:"repo"`
	PRNumber              int                        `json:"pr_number"`
	InitialHeadSHA        string                     `json:"initial_head_sha,omitempty"`
	RequiredReviewers     []string                   `json:"required_reviewers,omitempty"`
	RequiredChecks        []string                   `json:"required_checks,omitempty"`
	Connection            string                     `json:"connection"`
	Operation             string                     `json:"operation"`
	CLIArgs               []string                   `json:"cli_args,omitempty"`
	Input                 map[string]any             `json:"input,omitempty"`
	DirectEvidenceURL     string                     `json:"direct_evidence_url,omitempty"`
	FinishOnMatch         bool                       `json:"finish_on_match,omitempty"`
	EscalateAmbiguous     *bool                      `json:"escalate_ambiguous,omitempty"`
	VerifyBeforeNotify    *bool                      `json:"verify_before_notify,omitempty"`
	Backoff               PRBackoffPolicy            `json:"backoff,omitempty"`
	GrantID               string                     `json:"grant_id,omitempty"`
	AllowWrite            bool                       `json:"allow_write,omitempty"`
	RequestedExtraActions []ActionName               `json:"requested_extra_actions,omitempty"`
	SimulatedReplay       bool                       `json:"simulated_replay,omitempty"`
	AttachWaitTicket      *WaitTicketRegisterRequest `json:"attach_wait_ticket,omitempty"`
}

// CanonicalPRTarget formats the canonical target identifier `pr:<repo>#<pr_number>`.
func CanonicalPRTarget(repo string, prNumber int) string {
	return fmt.Sprintf("pr:%s#%d", strings.TrimSpace(repo), prNumber)
}

// DefaultPREvidenceURL builds a direct evidence URL for a GitHub PR (and optional commit SHA).
func DefaultPREvidenceURL(repo string, prNumber int, commitSHA string) string {
	r := strings.TrimSpace(repo)
	if r == "" || prNumber <= 0 {
		return ""
	}
	base := fmt.Sprintf("https://github.com/%s/pull/%d", r, prNumber)
	if sha := strings.TrimSpace(commitSHA); sha != "" {
		return base + "/commits/" + sha
	}
	return base
}

// PRTrackingRecord is the durable bbolt metadata record paired with a P2-12
// ReflexRule for P4-02 PR tracking, readback, backoff, evidence links, and
// optional P3-03 WaitTicket coordination.
type PRTrackingRecord struct {
	WatchVersion            int                    `json:"watch_version,omitempty"`
	PollInterval            string                 `json:"poll_interval,omitempty"`
	ReviewAnalysis          *PRReviewAnalysis      `json:"review_analysis,omitempty"`
	RuleID                  string                 `json:"rule_id"`
	GrantID                 string                 `json:"grant_id"`
	Workspace               string                 `json:"workspace,omitempty"`
	Recipient               string                 `json:"recipient"`
	Repo                    string                 `json:"repo"`
	PRNumber                int                    `json:"pr_number"`
	CurrentHeadSHA          string                 `json:"current_head_sha,omitempty"`
	CommitSeq               int64                  `json:"commit_seq,omitempty"`
	RequiredReviewers       []string               `json:"required_reviewers,omitempty"`
	RequiredChecks          []string               `json:"required_checks,omitempty"`
	Connection              string                 `json:"connection"`
	Operation               string                 `json:"operation"`
	CLIArgs                 []string               `json:"cli_args,omitempty"`
	Input                   map[string]any         `json:"input,omitempty"`
	DirectEvidenceURL       string                 `json:"direct_evidence_url,omitempty"`
	LatestCommitEvidenceURL string                 `json:"latest_commit_evidence_url,omitempty"`
	VerifyBeforeNotify      bool                   `json:"verify_before_notify"`
	VerificationState       PRVerificationState    `json:"verification_state"`
	LastReadbackState       CapabilityResultState  `json:"last_readback_state,omitempty"`
	LastConfirmation        CapabilityConfirmation `json:"last_confirmation,omitempty"`
	LastConfirmedAt         *time.Time             `json:"last_confirmed_at,omitempty"`
	LastCheckedAt           *time.Time             `json:"last_checked_at,omitempty"`
	LastErrorCode           string                 `json:"last_error_code,omitempty"`
	LastError               string                 `json:"last_error,omitempty"`
	BlockedReason           string                 `json:"blocked_reason,omitempty"`
	BlockedNextStep         string                 `json:"blocked_next_step,omitempty"`
	BackoffPolicy           PRBackoffPolicy        `json:"backoff_policy"`
	BackoffAttempts         int                    `json:"backoff_attempts"`
	CurrentBackoffMS        int                    `json:"current_backoff_ms"`
	NextRetryAt             *time.Time             `json:"next_retry_at,omitempty"`
	ReadbackCalls           int                    `json:"readback_calls"`
	NotificationCount       int                    `json:"notification_count"`
	NotifiedHeadSHAs        []string               `json:"notified_head_shas,omitempty"`
	AttachedWaitTicketID    string                 `json:"attached_wait_ticket_id,omitempty"`
	PermissionBoundary      PRPermissionBoundary   `json:"permission_boundary"`
	VerificationBoundary    PRVerificationBoundary `json:"verification_boundary"`
	CreatedAt               time.Time              `json:"created_at"`
	UpdatedAt               time.Time              `json:"updated_at"`
}

// PRTrackingEvent represents an inbound PR event (webhook/replay/polled signal)
// routed through the P4-02 PR tracking pipeline.
type PRTrackingEvent struct {
	Revision           string            `json:"revision,omitempty"`
	EventID            string            `json:"event_id,omitempty"`
	Kind               string            `json:"kind"`
	Repo               string            `json:"repo,omitempty"`
	PRNumber           int               `json:"pr_number,omitempty"`
	HeadSHA            string            `json:"head_sha,omitempty"`
	CommitSeq          int64             `json:"commit_seq,omitempty"`
	Reviewer           string            `json:"reviewer,omitempty"`
	ReviewState        string            `json:"review_state,omitempty"`
	Comment            string            `json:"comment,omitempty"`
	CheckName          string            `json:"check_name,omitempty"`
	CheckStatus        string            `json:"check_status,omitempty"`
	Approvals          map[string]string `json:"approvals,omitempty"`
	Checks             map[string]string `json:"checks,omitempty"`
	EvidenceURL        string            `json:"evidence_url,omitempty"`
	Timestamp          time.Time         `json:"timestamp,omitempty"`
	Incomplete         bool              `json:"incomplete,omitempty"`
	MissingFields      []string          `json:"missing_fields,omitempty"`
	RemoteDisconnected bool              `json:"remote_disconnected,omitempty"`
	Ambiguous          bool              `json:"ambiguous,omitempty"`
	AmbiguousReason    string            `json:"ambiguous_reason,omitempty"`
}

// PRQueryReport is returned by a one-shot ad-hoc PR query executed through the
// unified reflex pipeline without creating any persistent rule or notification.
type PRQueryReport struct {
	UnifiedReflexRun     TemporaryReflexResult  `json:"unified_reflex_run"`
	Snapshot             PRSnapshot             `json:"snapshot"`
	Ready                bool                   `json:"ready"`
	SkipReason           string                 `json:"skip_reason,omitempty"`
	MissingReviewers     []string               `json:"missing_reviewers,omitempty"`
	MissingChecks        []string               `json:"missing_checks,omitempty"`
	DirectEvidenceURL    string                 `json:"direct_evidence_url,omitempty"`
	ModelCalls           int                    `json:"model_calls"`
	PermissionBoundary   PRPermissionBoundary   `json:"permission_boundary"`
	VerificationBoundary PRVerificationBoundary `json:"verification_boundary"`
}

// PRDryRunReplayStep records one simulated step of an isolated dry-run replay
// sequence without mutating stored rule state, history, or dedup ledgers.
type PRDryRunReplayStep struct {
	StepIndex    int    `json:"step_index"`
	EventID      string `json:"event_id,omitempty"`
	Kind         string `json:"kind"`
	HeadSHA      string `json:"head_sha,omitempty"`
	Matched      bool   `json:"matched"`
	WouldNotify  bool   `json:"would_notify"`
	SkipReason   string `json:"skip_reason,omitempty"`
	NeedsModel   bool   `json:"needs_model,omitempty"`
	Deduplicated bool   `json:"deduplicated,omitempty"`
}

// PRDryRunReport is returned by DryRunPRTrackingRule with strictly zero real
// side effects and zero model calls.
type PRDryRunReport struct {
	RuleID                 string                 `json:"rule_id"`
	TrialReport            ReflexTrialReport      `json:"trial_report"`
	ReplaySteps            []PRDryRunReplayStep   `json:"replay_steps,omitempty"`
	PredictedNotifications int                    `json:"predicted_notifications"`
	SideEffects            int                    `json:"side_effects"`
	ModelCalls             int                    `json:"model_calls"`
	PermissionBoundary     PRPermissionBoundary   `json:"permission_boundary"`
	VerificationBoundary   PRVerificationBoundary `json:"verification_boundary"`
}

// PRTrackingEventOutcome describes the deterministic result of processing an
// inbound PR event or bounded poll tick against a PR tracking rule.
type PRTrackingEventOutcome struct {
	PendingJudgmentIDs  []string            `json:"pending_judgment_ids,omitempty"`
	RuleID              string              `json:"rule_id"`
	EventID             string              `json:"event_id,omitempty"`
	Outcome             string              `json:"outcome"`
	CurrentHeadSHA      string              `json:"current_head_sha,omitempty"`
	Matched             bool                `json:"matched"`
	NotificationSent    bool                `json:"notification_sent"`
	Deduplicated        bool                `json:"deduplicated,omitempty"`
	ReadbackPerformed   bool                `json:"readback_performed,omitempty"`
	CapabilityCalls     int                 `json:"capability_calls"`
	ModelCalls          int                 `json:"model_calls"`
	VerificationState   PRVerificationState `json:"verification_state"`
	DirectEvidenceURL   string              `json:"direct_evidence_url,omitempty"`
	BlockedReason       string              `json:"blocked_reason,omitempty"`
	NextStep            string              `json:"next_step,omitempty"`
	BackoffAttempts     int                 `json:"backoff_attempts,omitempty"`
	NextRetryAt         *time.Time          `json:"next_retry_at,omitempty"`
	PendingJudgmentID   string              `json:"pending_judgment_id,omitempty"`
	WaitTicketDelivered bool                `json:"wait_ticket_delivered,omitempty"`
	WaitTicketID        string              `json:"wait_ticket_id,omitempty"`
	RuleRuns            []ReflexRuleRun     `json:"rule_runs,omitempty"`
}
