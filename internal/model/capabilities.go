package model

import (
	"slices"
	"strings"
	"time"
)

// CapabilityKind classifies an explicitly registered external capability source (D157, capabilities.md).
type CapabilityKind string

const (
	CapabilityKindCLI          CapabilityKind = "cli"
	CapabilityKindMCP          CapabilityKind = "mcp"
	CapabilityKindExternalPage CapabilityKind = "external_page"
)

// ProcessOwnership distinguishes Dorothy-spawned local subprocesses from user-owned
// external services so disconnect/reconfigure never kills a user's existing process (V2-05).
type ProcessOwnership string

const (
	OwnershipManaged  ProcessOwnership = "managed"
	OwnershipExternal ProcessOwnership = "external"
)

// CapabilityResultState is the explicit multi-state envelope distinguishing
// confirmed values, empty results, explicit failures, unknown/unconfirmed states,
// and async accepted receipts (Issue #15, V2-04, V2-19).
type CapabilityResultState string

const (
	CapabilityStateOK       CapabilityResultState = "ok"
	CapabilityStateEmpty    CapabilityResultState = "empty"
	CapabilityStateFailed   CapabilityResultState = "failed"
	CapabilityStateUnknown  CapabilityResultState = "unknown"
	CapabilityStateAccepted CapabilityResultState = "accepted"
)

// CapabilityConfirmation mirrors the UI/status confirmation labels in capabilities.md §4.
type CapabilityConfirmation string

const (
	ConfirmationConfirmed         CapabilityConfirmation = "confirmed"
	ConfirmationInProgress        CapabilityConfirmation = "in_progress"
	ConfirmationNeedsCheck        CapabilityConfirmation = "needs_check"
	ConfirmationCannotAutoConfirm CapabilityConfirmation = "cannot_auto_confirm"
	ConfirmationRefreshFailed     CapabilityConfirmation = "refresh_failed"
)

// ReadbackMode declares how Dorothy verifies state changes for a capability connection (V2-19).
type ReadbackMode string

const (
	ReadbackDirect            ReadbackMode = "direct"
	ReadbackMCPNotify         ReadbackMode = "mcp_notify"
	ReadbackPostWriteReadback ReadbackMode = "post_write_readback"
	ReadbackFileWatchReadback ReadbackMode = "file_watch_readback"
	ReadbackBoundedPoll       ReadbackMode = "bounded_poll"
	ReadbackUnobservable      ReadbackMode = "unobservable"
)

// OperationExposure follows D15 discovery levels (always, on_demand, disabled).
type OperationExposure string

const (
	ExposureAlways   OperationExposure = "always"
	ExposureOnDemand OperationExposure = "on_demand"
	ExposureDisabled OperationExposure = "disabled"
)

// CredentialRef stores only a controlled environment variable reference, never plaintext secrets.
type CredentialRef struct {
	EnvVar  string `json:"env_var"`
	Account string `json:"account,omitempty"`
	Kind    string `json:"kind,omitempty"`
}

// CapabilityOperationSpec defines one explicitly exposed `dorothy app <connection> <operation>` entry.
type CapabilityOperationSpec struct {
	Name              string            `json:"name"`
	ToolName          string            `json:"tool_name,omitempty"`
	CLIArgs           []string          `json:"cli_args,omitempty"`
	Summary           string            `json:"summary,omitempty"`
	Exposure          OperationExposure `json:"exposure,omitempty"`
	Mutating          bool              `json:"mutating,omitempty"`
	RequiredArgs      []string          `json:"required_args,omitempty"`
	AllowedArgs       []string          `json:"allowed_args,omitempty"`
	ReadbackOperation string            `json:"readback_operation,omitempty"`
	ObjectRefField    string            `json:"object_ref_field,omitempty"`
	RevisionField     string            `json:"revision_field,omitempty"`
	ExpectedFields    []string          `json:"expected_fields,omitempty"`
	TimeoutMS         int               `json:"timeout_ms,omitempty"`
	Revoked           bool              `json:"revoked,omitempty"`
	RevokedAt         *time.Time        `json:"revoked_at,omitempty"`
	RevokedReason     string            `json:"revoked_reason,omitempty"`
}

// CapabilityConnectionConfig defines an explicitly registered CLI, standard MCP, or external page source.
// Dorothy never scans or hijacks ACP harness tool configs; only entries registered here are managed.
type CapabilityConnectionConfig struct {
	Name              string                    `json:"name"`
	Kind              CapabilityKind            `json:"kind"`
	Ownership         ProcessOwnership          `json:"ownership,omitempty"`
	Account           string                    `json:"account,omitempty"`
	Workspace         string                    `json:"workspace,omitempty"`
	WorkDir           string                    `json:"work_dir,omitempty"`
	Command           string                    `json:"command,omitempty"`
	BaseArgs          []string                  `json:"base_args,omitempty"`
	Endpoint          string                    `json:"endpoint,omitempty"`
	Transport         string                    `json:"transport,omitempty"`
	CredentialRefs    []CredentialRef           `json:"credential_refs,omitempty"`
	TimeoutMS         int                       `json:"timeout_ms,omitempty"`
	Readback          ReadbackMode              `json:"readback,omitempty"`
	PollMaxAttempts   int                       `json:"poll_max_attempts,omitempty"`
	PollIntervalMS    int                       `json:"poll_interval_ms,omitempty"`
	PollBackoffFactor float64                   `json:"poll_backoff_factor,omitempty"`
	Enabled           bool                      `json:"enabled"`
	Operations        []CapabilityOperationSpec `json:"operations,omitempty"`
	UpdatedAt         time.Time                 `json:"updated_at,omitempty"`
}

// CapabilityDiscoveredTool captures an upstream MCP tool's metadata with D41 untrusted fencing.
type CapabilityDiscoveredTool struct {
	Name               string   `json:"name"`
	DescriptionFenced  string   `json:"description_fenced,omitempty"`
	RequiredInputKeys  []string `json:"required_input_keys,omitempty"`
	PropertyKeys       []string `json:"property_keys,omitempty"`
	DisallowExtraInput bool     `json:"disallow_extra_input,omitempty"`
	UIResourceURI      string   `json:"ui_resource_uri,omitempty"`
	UIVisibility       []string `json:"ui_visibility,omitempty"`
	Untrusted          bool     `json:"untrusted"`
}

// MCPAppResource holds a host-verified standard MCP Apps `ui://` resource payload (P2-17, V2-06).
type MCPAppResource struct {
	Connection string    `json:"connection"`
	URI        string    `json:"uri"`
	MIMEType   string    `json:"mime_type"`
	HTML       string    `json:"html"`
	Digest     string    `json:"digest"`
	ByteSize   int       `json:"byte_size"`
	CSPNote    string    `json:"csp_note,omitempty"`
	FetchedAt  time.Time `json:"fetched_at"`
}

// CapabilityOperationStatus reports the live discoverable state of one managed operation.
type CapabilityOperationStatus struct {
	Connection         string            `json:"connection"`
	Operation          string            `json:"operation"`
	Address            string            `json:"address"`
	CLIUsage           string            `json:"cli_usage"`
	ToolName           string            `json:"tool_name,omitempty"`
	Summary            string            `json:"summary,omitempty"`
	Exposure           OperationExposure `json:"exposure"`
	Mutating           bool              `json:"mutating"`
	Trackable          bool              `json:"trackable"`
	Available          bool              `json:"available"`
	Revoked            bool              `json:"revoked,omitempty"`
	RevokedReason      string            `json:"revoked_reason,omitempty"`
	IncompatibleReason string            `json:"incompatible_reason,omitempty"`
	ReadbackOperation  string            `json:"readback_operation,omitempty"`
	UIResourceURI      string            `json:"ui_resource_uri,omitempty"`
	RequiredArgs       []string          `json:"required_args,omitempty"`
	AllowedArgs        []string          `json:"allowed_args,omitempty"`
}

// CapabilityCredentialStatus reports whether referenced env vars exist without disclosing values.
type CapabilityCredentialStatus struct {
	EnvVar  string `json:"env_var"`
	Account string `json:"account,omitempty"`
	Present bool   `json:"present"`
}

// CapabilityHealth summarizes connection health, discovered tools, and affected waits.
type CapabilityHealth struct {
	Connection         string                       `json:"connection"`
	Kind               CapabilityKind               `json:"kind"`
	Ownership          ProcessOwnership             `json:"ownership"`
	Account            string                       `json:"account,omitempty"`
	Workspace          string                       `json:"workspace,omitempty"`
	Endpoint           string                       `json:"endpoint,omitempty"`
	Readback           ReadbackMode                 `json:"readback"`
	Trackable          bool                         `json:"trackable"`
	Enabled            bool                         `json:"enabled"`
	Available          bool                         `json:"available"`
	Connected          bool                         `json:"connected"`
	State              string                       `json:"state"`
	UnavailableReason  string                       `json:"unavailable_reason,omitempty"`
	Credentials        []CapabilityCredentialStatus `json:"credentials,omitempty"`
	DiscoveredTools    []CapabilityDiscoveredTool   `json:"discovered_tools,omitempty"`
	ManagedOperations  []CapabilityOperationStatus  `json:"managed_operations,omitempty"`
	AffectedWaits      []string                     `json:"affected_waits,omitempty"`
	ToolCatalogVersion int                          `json:"tool_catalog_version,omitempty"`
	LastProbedAt       time.Time                    `json:"last_probed_at,omitempty"`
}

// CapabilityCatalogResponse is returned by GET /v1/apps (`dorothy app list`).
type CapabilityCatalogResponse struct {
	Connections []CapabilityHealth          `json:"connections"`
	Operations  []CapabilityOperationStatus `json:"operations"`
	Hint        string                      `json:"hint,omitempty"`
}

// CapabilityInvokeRequest carries inputs to `dorothy app <connection> <operation>` or refresh.
type CapabilityInvokeRequest struct {
	Connection       string         `json:"connection,omitempty"`
	Operation        string         `json:"operation,omitempty"`
	Args             []string       `json:"args,omitempty"`
	Input            map[string]any `json:"input,omitempty"`
	Stdin            string         `json:"stdin,omitempty"`
	FilePath         string         `json:"file_path,omitempty"`
	ObjectRef        string         `json:"object_ref,omitempty"`
	ExpectedRevision string         `json:"expected_revision,omitempty"`
	ViewID           string         `json:"view_id,omitempty"`
	TimeoutMS        int            `json:"timeout_ms,omitempty"`
}

// CapabilityInvokeResult is the structured four-state+ok response envelope for managed capability calls.
type CapabilityInvokeResult struct {
	State              CapabilityResultState  `json:"state"`
	Confirmation       CapabilityConfirmation `json:"confirmation"`
	Trackable          bool                   `json:"trackable"`
	Source             string                 `json:"source"`
	Connection         string                 `json:"connection"`
	Operation          string                 `json:"operation"`
	Kind               CapabilityKind         `json:"kind"`
	Account            string                 `json:"account,omitempty"`
	ObjectRef          string                 `json:"object_ref,omitempty"`
	TargetRevision     string                 `json:"target_revision,omitempty"`
	Summary            string                 `json:"summary"`
	Content            string                 `json:"content,omitempty"`
	Wrapped            bool                   `json:"wrapped,omitempty"`
	Structured         map[string]any         `json:"structured,omitempty"`
	MissingFields      []string               `json:"missing_fields,omitempty"`
	ExitCode           *int                   `json:"exit_code,omitempty"`
	ErrorCode          string                 `json:"error_code,omitempty"`
	Error              string                 `json:"error,omitempty"`
	KnownEvidence      string                 `json:"known_evidence,omitempty"`
	ManualCheckHint    string                 `json:"manual_check_hint,omitempty"`
	ReadbackPerformed  bool                   `json:"readback_performed,omitempty"`
	ReadbackOperation  string                 `json:"readback_operation,omitempty"`
	PollAttempts       int                    `json:"poll_attempts,omitempty"`
	PollMaxAttempts    int                    `json:"poll_max_attempts,omitempty"`
	PollStopped        bool                   `json:"poll_stopped,omitempty"`
	NextPollIntervalMS int                    `json:"next_poll_interval_ms,omitempty"`
	ConfirmedAt        *time.Time             `json:"confirmed_at,omitempty"`
	CheckedAt          time.Time              `json:"checked_at"`
	DelayedNotice      string                 `json:"delayed_notice,omitempty"`
	WokeModel          bool                   `json:"woke_model"`
}

// CapabilityDisconnectReport describes the result of disconnecting or removing a connection (V2-05).
type CapabilityDisconnectReport struct {
	Connection               string           `json:"connection"`
	Ownership                ProcessOwnership `json:"ownership"`
	Removed                  bool             `json:"removed"`
	ProcessTerminated        bool             `json:"process_terminated"`
	ExternalProcessUntouched bool             `json:"external_process_untouched"`
	AffectedWaits            []string         `json:"affected_waits,omitempty"`
	Message                  string           `json:"message"`
}

// CapabilityRevokeRequest is the payload for revoking a single `dorothy app` operation (V2-05, V2-71).
type CapabilityRevokeRequest struct {
	Reason string `json:"reason,omitempty"`
}

// CapabilityRevokeReport describes the outcome of single-operation revocation.
type CapabilityRevokeReport struct {
	Connection             string   `json:"connection"`
	Operation              string   `json:"operation"`
	Revoked                bool     `json:"revoked"`
	Reason                 string   `json:"reason,omitempty"`
	AffectedWaits          []string `json:"affected_waits,omitempty"`
	HarnessConfigUntouched bool     `json:"harness_config_untouched"`
	Message                string   `json:"message"`
}

// CapabilityWaitCondition defines a deterministic structured condition checked without model inference (V2-11).
type CapabilityWaitCondition struct {
	Field                string   `json:"field,omitempty"`
	Equals               string   `json:"equals,omitempty"`
	RequiredApprovers    []string `json:"required_approvers,omitempty"`
	RequiredChecksPassed bool     `json:"required_checks_passed,omitempty"`
	ReviewDecision       string   `json:"review_decision,omitempty"`
}

// CapabilityWaitSpec registers a durable, deterministic external object wait (V2-11, V2-19).
type CapabilityWaitSpec struct {
	ID              string                  `json:"id,omitempty"`
	Connection      string                  `json:"connection"`
	Operation       string                  `json:"operation"`
	ObjectRef       string                  `json:"object_ref"`
	TargetRevision  string                  `json:"target_revision"`
	Args            []string                `json:"args,omitempty"`
	Input           map[string]any          `json:"input,omitempty"`
	Condition       CapabilityWaitCondition `json:"condition"`
	PollMaxAttempts int                     `json:"poll_max_attempts,omitempty"`
	PollIntervalMS  int                     `json:"poll_interval_ms,omitempty"`
	BackoffFactor   float64                 `json:"backoff_factor,omitempty"`
}

// CapabilityWaitRecord tracks durable readback and single-notification state for an external wait.
type CapabilityWaitRecord struct {
	ID                      string                  `json:"id"`
	Source                  string                  `json:"source"`
	Connection              string                  `json:"connection"`
	Operation               string                  `json:"operation"`
	ObjectRef               string                  `json:"object_ref"`
	TargetRevision          string                  `json:"target_revision"`
	Args                    []string                `json:"args,omitempty"`
	Input                   map[string]any          `json:"input,omitempty"`
	Condition               CapabilityWaitCondition `json:"condition"`
	Status                  string                  `json:"status"`
	BlockedReason           string                  `json:"blocked_reason,omitempty"`
	ReadbackMode            ReadbackMode            `json:"readback_mode"`
	Trackable               bool                    `json:"trackable"`
	NotificationKey         string                  `json:"notification_key"`
	NotifiedCount           int                     `json:"notified_count"`
	IgnoredStaleEvents      int                     `json:"ignored_stale_events"`
	IgnoredDuplicateEvents  int                     `json:"ignored_duplicate_events"`
	IgnoredIrrelevantEvents int                     `json:"ignored_irrelevant_events"`
	PollAttempts            int                     `json:"poll_attempts"`
	PollMaxAttempts         int                     `json:"poll_max_attempts"`
	PollIntervalMS          int                     `json:"poll_interval_ms"`
	BackoffFactor           float64                 `json:"backoff_factor"`
	CurrentIntervalMS       int                     `json:"current_interval_ms"`
	NextCheckAt             *time.Time              `json:"next_check_at,omitempty"`
	LastConfirmedRevision   string                  `json:"last_confirmed_revision,omitempty"`
	LastConfirmedState      CapabilityResultState   `json:"last_confirmed_state,omitempty"`
	LastConfirmedAt         *time.Time              `json:"last_confirmed_at,omitempty"`
	CreatedAt               time.Time               `json:"created_at"`
	UpdatedAt               time.Time               `json:"updated_at"`
}

// CapabilityExternalEvent represents an incoming MCP notification, external review/check event,
// file change observation, or reconnect signal (V2-11, V2-19).
type CapabilityExternalEvent struct {
	EventID    string         `json:"event_id"`
	Kind       string         `json:"kind"`
	Connection string         `json:"connection"`
	ObjectRef  string         `json:"object_ref,omitempty"`
	Revision   string         `json:"revision,omitempty"`
	Payload    map[string]any `json:"payload,omitempty"`
	ReceivedAt time.Time      `json:"received_at,omitempty"`
}

// CapabilityEventOutcome reports how a deterministic wait or catalog reacted to an external event.
type CapabilityEventOutcome struct {
	EventID          string                  `json:"event_id,omitempty"`
	Action           string                  `json:"action"`
	WaitID           string                  `json:"wait_id,omitempty"`
	Connection       string                  `json:"connection,omitempty"`
	ObjectRef        string                  `json:"object_ref,omitempty"`
	TargetRevision   string                  `json:"target_revision,omitempty"`
	Notified         bool                    `json:"notified"`
	WokeModel        bool                    `json:"woke_model"`
	CatalogRefreshed bool                    `json:"catalog_refreshed,omitempty"`
	Result           *CapabilityInvokeResult `json:"result,omitempty"`
	Reason           string                  `json:"reason,omitempty"`
}

// CapabilityFileReadbackResult reports debounced file change readback with draft protection (V2-19).
type CapabilityFileReadbackResult struct {
	Path             string                 `json:"path"`
	State            CapabilityResultState  `json:"state"`
	Confirmation     CapabilityConfirmation `json:"confirmation"`
	DiskRevision     string                 `json:"disk_revision,omitempty"`
	ExpectedRevision string                 `json:"expected_revision,omitempty"`
	DraftPreserved   bool                   `json:"draft_preserved"`
	ConflictDetected bool                   `json:"conflict_detected"`
	CoalescedEvents  int                    `json:"coalesced_events"`
	Content          string                 `json:"content,omitempty"`
	Wrapped          bool                   `json:"wrapped,omitempty"`
	CheckedAt        time.Time              `json:"checked_at"`
	WokeModel        bool                   `json:"woke_model"`
	Summary          string                 `json:"summary"`
}

// CapabilityEventPayload is emitted on Core's Event bus when a deterministic wait notifies
// or capability catalog changes (zero inference).
type CapabilityEventPayload struct {
	Connection     string `json:"connection,omitempty"`
	Operation      string `json:"operation,omitempty"`
	WaitID         string `json:"wait_id,omitempty"`
	ObjectRef      string `json:"object_ref,omitempty"`
	TargetRevision string `json:"target_revision,omitempty"`
	Summary        string `json:"summary,omitempty"`
	WokeModel      bool   `json:"woke_model"`
}

// ReservedTopLevelCommands lists core `dorothy` top-level commands that external connections may never shadow (V2-04).
var ReservedTopLevelCommands = []string{
	"serve", "status", "actions", "config", "stop", "settings", "message",
	"agreement", "cognition", "history", "reminder", "browser", "segment",
	"dream", "app", "batch", "reflex", "task", "help",
}

// ReservedAppVerbs lists `dorothy app <verb>` subcommands reserved for Dorothy's shell/observation and
// capability management namespace (operations.md §2, V2-04).
var ReservedAppVerbs = []string{
	"list", "open", "close", "focus", "snapshot", "screenshot",
	"register", "remove", "probe", "revoke", "refresh", "watch", "watches", "event", "health", "import-plugin",
}

// IsReservedCapabilityName reports whether name collides with any core command or reserved `dorothy app` verb.
func IsReservedCapabilityName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return true
	}
	return slices.Contains(ReservedTopLevelCommands, lower) || slices.Contains(ReservedAppVerbs, lower)
}

// IsForbiddenCapabilityCredentialEnv reports whether envName belongs to Dorothy's own IPC/owner auth
// and therefore must never be passed into external tools (V2-71).
func IsForbiddenCapabilityCredentialEnv(envName string) bool {
	upper := strings.ToUpper(strings.TrimSpace(envName))
	switch upper {
	case "DOROTHY_TOKEN", "DOROTHY_OWNER_TOKEN", "DOROTHY_ADDR", "DOROTHY_HOME", "DOROTHY_RESTRICTED":
		return true
	default:
		return false
	}
}
