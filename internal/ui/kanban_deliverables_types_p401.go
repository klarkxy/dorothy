package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"dorothy/internal/model"
)

const (
	// DefaultLargeFileThresholdBytes marks files larger than 256 KiB for chunked,
	// on-demand slice reads instead of eager full-file loading (P4-01 step 3).
	DefaultLargeFileThresholdBytes int64 = 256 * 1024
	// DefaultFileSliceBytes is the default chunk size for on-demand file reads.
	DefaultFileSliceBytes int64 = 32 * 1024
	// MaxFileSliceBytes caps a single on-demand slice read to bound memory/I/O.
	MaxFileSliceBytes int64 = 128 * 1024
	// DefaultDiffSliceLines is the default line window for on-demand diff paging.
	DefaultDiffSliceLines = 200
	// DefaultCheckOutputMaxBytes caps inline check output log excerpts.
	DefaultCheckOutputMaxBytes int64 = 16 * 1024

	p401BinarySniffBytes = 8192
	p401NarrowWidthPx    = 460
	p401WideWidthPx      = 920
	p401DefaultHeightPx  = 780
)

// Sentinel errors for P4-01 Kanban deliverables, version-bound diff inspection,
// on-demand reading, external tool opening, and stale write-back protection.
var (
	ErrDeliverableNotOpen        = errors.New("kanban deliverables: panel is not open")
	ErrDeliverableTaskNotFound   = errors.New("kanban deliverables: task not found")
	ErrDiffSessionNotFound       = errors.New("kanban deliverables: diff session not found")
	ErrDiffRefNotFound           = errors.New("kanban deliverables: frozen diff reference not found")
	ErrDiffRefExpired            = errors.New("kanban deliverables: frozen diff reference expired or view changed")
	ErrDiffRefReleased           = errors.New("kanban deliverables: frozen diff reference already released")
	ErrDiffWriteConflict         = errors.New("kanban deliverables: file changed or stale version; current draft preserved")
	ErrDeliverablePathOutOfScope = errors.New("kanban deliverables: path lies outside authorized task working copy or archive")
	ErrExternalToolUnavailable   = errors.New("kanban deliverables: external tool is unavailable")
	ErrDeliverableFileMissing    = errors.New("kanban deliverables: target file is missing on disk")
	ErrDeliverableBinaryFile     = errors.New("kanban deliverables: binary file does not support text slice or text write-back")
)

// WorkCopyDeliverableProvider supplies persisted P3-04 work-copy leases and
// versioned artifact bundles. *core.Engine implements this interface directly.
type WorkCopyDeliverableProvider interface {
	ListWorkCopyArtifacts(taskID, leaseID string) ([]model.WorkCopyArtifactBundle, error)
	GetWorkCopyArtifact(artifactID string) (model.WorkCopyArtifactBundle, bool, error)
	ListWorkCopyLeases(taskID, segmentID string) ([]model.WorkCopyLease, error)
}

// ExternalToolSpec describes an external editor/diff tool and its availability.
type ExternalToolSpec struct {
	ToolID      string `json:"tool_id"`
	DisplayName string `json:"display_name"`
	Command     string `json:"command,omitempty"`
	Available   bool   `json:"available"`
	Reason      string `json:"reason,omitempty"`
}

// ExternalToolOpenResult reports the honest outcome of trying to open a file or
// deliverable location in its original external tool (P4-01 step 3).
type ExternalToolOpenResult struct {
	Opened       bool             `json:"opened"`
	Tool         ExternalToolSpec `json:"tool"`
	TargetPath   string           `json:"target_path"`
	Line         int              `json:"line,omitempty"`
	Degraded     bool             `json:"degraded,omitempty"`
	FallbackHint string           `json:"fallback_hint,omitempty"`
	CopyablePath string           `json:"copyable_path,omitempty"`
	ErrorCode    string           `json:"error_code,omitempty"`
}

// ExternalToolLauncher abstracts probing and launching an external editor/viewer
// so offline tests never spawn desktop GUI processes while preserving the real
// "open in original tool" contract.
type ExternalToolLauncher interface {
	Probe(toolID string) ExternalToolSpec
	Open(ctx context.Context, toolID, targetPath string, line int) (ExternalToolOpenResult, error)
}

// DefaultExternalToolLauncher probes local PATH tools and safely degrades when
// tools are missing or execution is disabled in offline/headless mode.
type DefaultExternalToolLauncher struct {
	DisableExec bool
	LookPathFn  func(file string) (string, error)
}

// Probe reports availability for known external editor/viewer tools.
func (l *DefaultExternalToolLauncher) Probe(toolID string) ExternalToolSpec {
	id := strings.TrimSpace(toolID)
	if id == "" {
		id = "vscode"
	}
	lookPath := exec.LookPath
	if l != nil && l.LookPathFn != nil {
		lookPath = l.LookPathFn
	}
	var cmdName, display string
	switch strings.ToLower(id) {
	case "vscode", "code":
		id = "vscode"
		cmdName = "code"
		display = "VS Code"
	case "git", "git_difftool":
		id = "git_difftool"
		cmdName = "git"
		display = "Git Diff"
	case "system_default", "explorer", "open":
		id = "system_default"
		display = "系统默认程序"
		switch runtime.GOOS {
		case "windows":
			cmdName = "explorer.exe"
		case "darwin":
			cmdName = "open"
		default:
			cmdName = "xdg-open"
		}
	default:
		cmdName = id
		display = id
	}

	resolved, err := lookPath(cmdName)
	if err != nil || strings.TrimSpace(resolved) == "" {
		return ExternalToolSpec{
			ToolID:      id,
			DisplayName: display,
			Command:     cmdName,
			Available:   false,
			Reason:      fmt.Sprintf("未在系统 PATH 中找到外部工具 %q", cmdName),
		}
	}
	return ExternalToolSpec{
		ToolID:      id,
		DisplayName: display,
		Command:     resolved,
		Available:   true,
	}
}

// Open verifies availability and either launches the tool or returns a structured
// degraded fallback without pretending success.
func (l *DefaultExternalToolLauncher) Open(ctx context.Context, toolID, targetPath string, line int) (ExternalToolOpenResult, error) {
	spec := l.Probe(toolID)
	cleanPath := filepath.Clean(strings.TrimSpace(targetPath))
	if !spec.Available {
		return ExternalToolOpenResult{
			Opened:       false,
			Tool:         spec,
			TargetPath:   cleanPath,
			Line:         line,
			Degraded:     true,
			CopyablePath: cleanPath,
			ErrorCode:    "external_tool_unavailable",
			FallbackHint: fmt.Sprintf("外部工具 %s 当前不可用（%s）；已在看板内保留只读差异视图与可复制路径。", spec.DisplayName, spec.Reason),
		}, ErrExternalToolUnavailable
	}
	if _, err := os.Stat(cleanPath); err != nil {
		return ExternalToolOpenResult{
			Opened:       false,
			Tool:         spec,
			TargetPath:   cleanPath,
			Line:         line,
			Degraded:     true,
			CopyablePath: cleanPath,
			ErrorCode:    "file_missing",
			FallbackHint: "原路径文件已缺失或被移动，无法在原工具打开；请查看已归档差异快照。",
		}, ErrDeliverableFileMissing
	}
	if l == nil || l.DisableExec {
		return ExternalToolOpenResult{
			Opened:       false,
			Tool:         spec,
			TargetPath:   cleanPath,
			Line:         line,
			Degraded:     true,
			CopyablePath: cleanPath,
			ErrorCode:    "desktop_exec_disabled_offline",
			FallbackHint: "当前处于离线/无桌面实机模式（D158 待实测），已保留原工具打开入口与可复制路径。",
		}, ErrExternalToolUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var args []string
	switch spec.ToolID {
	case "vscode":
		if line > 0 {
			args = []string{"--goto", fmt.Sprintf("%s:%d", cleanPath, line)}
		} else {
			args = []string{"--", cleanPath}
		}
	default:
		if runtime.GOOS == "windows" {
			args = []string{cleanPath}
		} else {
			args = []string{"--", cleanPath}
		}
	}
	cmd := exec.CommandContext(ctx, spec.Command, args...)
	if err := cmd.Start(); err != nil {
		return ExternalToolOpenResult{
			Opened:       false,
			Tool:         spec,
			TargetPath:   cleanPath,
			Line:         line,
			Degraded:     true,
			CopyablePath: cleanPath,
			ErrorCode:    "external_tool_launch_failed",
			FallbackHint: fmt.Sprintf("启动 %s 失败：%v；已保留看板内视图与可复制路径。", spec.DisplayName, err),
		}, err
	}
	return ExternalToolOpenResult{
		Opened:       true,
		Tool:         spec,
		TargetPath:   cleanPath,
		Line:         line,
		CopyablePath: cleanPath,
	}, nil
}

// DeliverableBaseInfo records the exact verified base commit/fingerprint, working
// copy, and artifact version anchoring a task's deliverables (D149, P3-04).
type DeliverableBaseInfo struct {
	BaseLocated         bool                         `json:"base_located"`
	IsolationMode       model.WorkCopyIsolationMode  `json:"isolation_mode,omitempty"`
	IsGitRepo           bool                         `json:"is_git_repo"`
	SourceRootPath      string                       `json:"source_root_path,omitempty"`
	WorkCopyPath        string                       `json:"work_copy_path,omitempty"`
	BaseCommit          string                       `json:"base_commit,omitempty"`
	BaseBranch          string                       `json:"base_branch,omitempty"`
	CurrentCommit       string                       `json:"current_commit,omitempty"`
	CurrentSourceHead   string                       `json:"current_source_head,omitempty"`
	BranchHeadMoved     bool                         `json:"branch_head_moved,omitempty"`
	BaseFingerprint     string                       `json:"base_fingerprint,omitempty"`
	ArtifactID          string                       `json:"artifact_id,omitempty"`
	ArtifactRef         string                       `json:"artifact_ref,omitempty"`
	ArtifactVersion     int                          `json:"artifact_version,omitempty"`
	AttemptID           string                       `json:"attempt_id,omitempty"`
	LeaseID             string                       `json:"lease_id,omitempty"`
	OriginSegmentID     string                       `json:"origin_segment_id,omitempty"`
	SourceSegmentID     string                       `json:"source_segment_id,omitempty"`
	MasterDraftIntact   bool                         `json:"master_draft_intact"`
	MasterModifiedFiles []string                     `json:"master_modified_files,omitempty"`
	Boundary            model.WorkCopyBoundaryReport `json:"boundary"`
}

// DeliverableFileEntry represents one changed file in a task's deliverable bundle
// with graceful degradation metadata for large, binary, or missing files.
type DeliverableFileEntry struct {
	Path               string           `json:"path"`
	Status             string           `json:"status"`
	SizeBytes          int64            `json:"size_bytes,omitempty"`
	SHA256             string           `json:"sha256,omitempty"`
	IsBinary           bool             `json:"is_binary,omitempty"`
	IsLarge            bool             `json:"is_large,omitempty"`
	IsMissing          bool             `json:"is_missing,omitempty"`
	Truncated          bool             `json:"truncated,omitempty"`
	MimeHint           string           `json:"mime_hint,omitempty"`
	FileDiff           string           `json:"file_diff,omitempty"`
	DiffTotalLines     int              `json:"diff_total_lines,omitempty"`
	LivePath           string           `json:"live_path,omitempty"`
	DegradedReason     string           `json:"degraded_reason,omitempty"`
	DegradedHint       string           `json:"degraded_hint,omitempty"`
	OpenInOriginalTool ExternalToolSpec `json:"open_in_original_tool"`
}

// DeliverableCheckEntry captures one verification/test check record bound to the
// artifact version, including bounded output excerpts for failed checks.
type DeliverableCheckEntry struct {
	Command         string    `json:"command,omitempty"`
	Passed          bool      `json:"passed"`
	ExitCode        int       `json:"exit_code,omitempty"`
	Summary         string    `json:"summary,omitempty"`
	OutputRef       string    `json:"output_ref,omitempty"`
	OutputExcerpt   string    `json:"output_excerpt,omitempty"`
	OutputTruncated bool      `json:"output_truncated,omitempty"`
	OutputMissing   bool      `json:"output_missing,omitempty"`
	RecordedAt      time.Time `json:"recorded_at,omitempty"`
}

// DeliverableLocation describes a concrete archived or working-copy deliverable path.
type DeliverableLocation struct {
	Path               string           `json:"path"`
	Kind               string           `json:"kind"` // "manifest" | "patch" | "test_evidence" | "workcopy" | "artifact"
	Exists             bool             `json:"exists"`
	SizeBytes          int64            `json:"size_bytes,omitempty"`
	OpenInOriginalTool ExternalToolSpec `json:"open_in_original_tool"`
}

// TaskDeliverableSnapshot is the complete, read-only deliverable view shown inside
// the reused Kanban side WebView for one task (P4-01 step 1, D149).
type TaskDeliverableSnapshot struct {
	TaskID             string                  `json:"task_id"`
	Title              string                  `json:"title"`
	ReadableSource     string                  `json:"readable_source,omitempty"`
	Workspace          string                  `json:"workspace,omitempty"`
	AnchorMasterMsgID  string                  `json:"anchor_master_msg_id,omitempty"`
	AcceptanceCriteria []string                `json:"acceptance_criteria,omitempty"`
	Status             string                  `json:"status"`
	DisplayPhase       KanbanDisplayPhase      `json:"display_phase"`
	StatusLabelZH      string                  `json:"status_label_zh"`
	TaskVersion        int                     `json:"task_version"`
	ControlVersion     int64                   `json:"control_version"`
	Controller         string                  `json:"controller,omitempty"`
	TakenOver          bool                    `json:"taken_over,omitempty"`
	ProgressNote       string                  `json:"progress_note,omitempty"`
	Evidence           string                  `json:"evidence,omitempty"`
	HandoffRef         string                  `json:"handoff_ref,omitempty"`
	Summary            string                  `json:"summary,omitempty"`
	Base               DeliverableBaseInfo     `json:"base"`
	Files              []DeliverableFileEntry  `json:"files,omitempty"`
	Checks             []DeliverableCheckEntry `json:"checks,omitempty"`
	FailedChecks       []DeliverableCheckEntry `json:"failed_checks,omitempty"`
	ArtifactLocations  []DeliverableLocation   `json:"artifact_locations,omitempty"`
	MissingEvidence    []string                `json:"missing_evidence,omitempty"`
	AvailableVersions  []int                   `json:"available_versions,omitempty"`
	FromCache          bool                    `json:"from_cache"`
	ExecutionTriggered bool                    `json:"execution_triggered"` // invariant: always false
	LoadedAt           time.Time               `json:"loaded_at"`
}

// OpenDiffSession binds one opened file diff strictly to
// (TaskID, SourceSegmentID, ArtifactVersion / BaseCommit, FilePath) so two
// same-named files from different tasks never collide or cross-reference (V4-01).
type OpenDiffSession struct {
	DiffSessionID      string           `json:"diff_session_id"`
	TaskID             string           `json:"task_id"`
	TaskTitle          string           `json:"task_title,omitempty"`
	SourceSegmentID    string           `json:"source_segment_id,omitempty"`
	OriginSegmentID    string           `json:"origin_segment_id,omitempty"`
	AttemptID          string           `json:"attempt_id,omitempty"`
	LeaseID            string           `json:"lease_id,omitempty"`
	ArtifactID         string           `json:"artifact_id,omitempty"`
	ArtifactRef        string           `json:"artifact_ref,omitempty"`
	ArtifactVersion    int              `json:"artifact_version"`
	BaseCommit         string           `json:"base_commit,omitempty"`
	BaseFingerprint    string           `json:"base_fingerprint,omitempty"`
	FilePath           string           `json:"file_path"`
	LivePath           string           `json:"live_path,omitempty"`
	WorkCopyPath       string           `json:"work_copy_path,omitempty"`
	SourceRootPath     string           `json:"source_root_path,omitempty"`
	ArchiveDir         string           `json:"archive_dir,omitempty"`
	Status             string           `json:"status,omitempty"`
	IsBinary           bool             `json:"is_binary,omitempty"`
	IsLarge            bool             `json:"is_large,omitempty"`
	IsMissing          bool             `json:"is_missing,omitempty"`
	MimeHint           string           `json:"mime_hint,omitempty"`
	DegradedReason     string           `json:"degraded_reason,omitempty"`
	DegradedHint       string           `json:"degraded_hint,omitempty"`
	OpenedSHA256       string           `json:"opened_sha256,omitempty"`
	OpenedSizeBytes    int64            `json:"opened_size_bytes,omitempty"`
	OpenedContent      string           `json:"-"` // kept in host memory for old-vs-new drift diff; never dumped unbounded
	ArchivedFileDiff   string           `json:"archived_file_diff,omitempty"`
	DiffTotalLines     int              `json:"diff_total_lines,omitempty"`
	OpenInOriginalTool ExternalToolSpec `json:"open_in_original_tool"`
	ViewID             string           `json:"view_id,omitempty"`
	NavEpoch           uint64           `json:"nav_epoch,omitempty"`
	Origin             string           `json:"origin,omitempty"`
	OpenedAt           time.Time        `json:"opened_at"`
}

func (s *OpenDiffSession) clone() *OpenDiffSession {
	if s == nil {
		return nil
	}
	cp := *s
	return &cp
}

// DeliverableDiffRef is a send-time frozen, request-scoped reference anchoring a
// master question or follow-up strictly to the original (TaskID, SourceSegmentID,
// ArtifactVersion, BaseCommit, FilePath) even after switching tasks (V4-01).
type DeliverableDiffRef struct {
	RequestID       string    `json:"request_id"`
	DiffSessionID   string    `json:"diff_session_id"`
	TaskID          string    `json:"task_id"`
	SourceSegmentID string    `json:"source_segment_id,omitempty"`
	AttemptID       string    `json:"attempt_id,omitempty"`
	ArtifactID      string    `json:"artifact_id,omitempty"`
	ArtifactRef     string    `json:"artifact_ref,omitempty"`
	ArtifactVersion int       `json:"artifact_version"`
	BaseCommit      string    `json:"base_commit,omitempty"`
	BaseFingerprint string    `json:"base_fingerprint,omitempty"`
	FilePath        string    `json:"file_path"`
	LineRange       string    `json:"line_range,omitempty"`
	SelectedExcerpt string    `json:"selected_excerpt,omitempty"`
	FileSHA256      string    `json:"file_sha256,omitempty"`
	ViewID          string    `json:"view_id,omitempty"`
	NavEpoch        uint64    `json:"nav_epoch,omitempty"`
	Origin          string    `json:"origin,omitempty"`
	FrozenAt        time.Time `json:"frozen_at"`
	Ephemeral       bool      `json:"ephemeral"`
	Released        bool      `json:"released,omitempty"`
	Invalidated     bool      `json:"invalidated,omitempty"`
	InvalidatedNote string    `json:"invalidated_note,omitempty"`
}

// AllowInMemoryOrDream reports false: transient diff refs never enter long-term memory.
func (r *DeliverableDiffRef) AllowInMemoryOrDream() bool { return false }

// AllowInBackgroundDelegation reports false: transient diff refs never leak to background workers.
func (r *DeliverableDiffRef) AllowInBackgroundDelegation() bool { return false }

func (r *DeliverableDiffRef) clone() *DeliverableDiffRef {
	if r == nil {
		return nil
	}
	cp := *r
	return &cp
}

// LightweightSummary formats the concise, version-bound prompt anchor referencing
// the exact task, source segment, artifact version, base commit, and file path.
func (r *DeliverableDiffRef) LightweightSummary() string {
	if r == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[差异引用 task_id=%s", r.TaskID)
	if r.SourceSegmentID != "" {
		fmt.Fprintf(&b, " segment=%s", r.SourceSegmentID)
	}
	if r.ArtifactVersion > 0 {
		fmt.Fprintf(&b, " artifact=v%d", r.ArtifactVersion)
	}
	if r.ArtifactID != "" {
		fmt.Fprintf(&b, " artifact_id=%s", r.ArtifactID)
	}
	if r.BaseCommit != "" {
		short := r.BaseCommit
		if len(short) > 12 {
			short = short[:12]
		}
		fmt.Fprintf(&b, " base=%s", short)
	} else if r.BaseFingerprint != "" {
		short := r.BaseFingerprint
		if len(short) > 12 {
			short = short[:12]
		}
		fmt.Fprintf(&b, " fp=%s", short)
	}
	if r.FilePath != "" {
		fmt.Fprintf(&b, " file=%s", r.FilePath)
	}
	if r.LineRange != "" {
		fmt.Fprintf(&b, " range=%s", r.LineRange)
	}
	b.WriteByte(']')
	return b.String()
}

// DiffQuestionContext is the resolved payload for a master question asked about
// a specific opened diff after switching tasks or files (V4-01).
type DiffQuestionContext struct {
	RequestID             string              `json:"request_id"`
	Question              string              `json:"question"`
	Ref                   *DeliverableDiffRef `json:"ref"`
	Summary               string              `json:"summary"`
	ArchivedDiffExcerpt   string              `json:"archived_diff_excerpt,omitempty"`
	TargetDrifted         bool                `json:"target_drifted,omitempty"`
	NewerArtifactVersion  int                 `json:"newer_artifact_version,omitempty"`
	LiveFileChanged       bool                `json:"live_file_changed,omitempty"`
	LiveSHA256            string              `json:"live_sha256,omitempty"`
	DriftNote             string              `json:"drift_note,omitempty"`
	OldVsNewDiff          string              `json:"old_vs_new_diff,omitempty"`
	FetchedUnrelatedFiles bool                `json:"fetched_unrelated_files"` // invariant: false
	WokeExecution         bool                `json:"woke_execution"`          // invariant: false
}

// DiffFollowUpResult records a version-anchored follow-up requirement attached to
// a specific diff session (P4-01 step 2).
type DiffFollowUpResult struct {
	DiffSessionID   string                        `json:"diff_session_id"`
	TaskID          string                        `json:"task_id"`
	SourceSegmentID string                        `json:"source_segment_id,omitempty"`
	ArtifactVersion int                           `json:"artifact_version"`
	BaseCommit      string                        `json:"base_commit,omitempty"`
	FilePath        string                        `json:"file_path"`
	AnchoredMessage string                        `json:"anchored_message"`
	DeliveryMode    string                        `json:"delivery_mode"` // "steer_soft" | "steer_interrupt" | "master_message" | "sealed_proposal"
	SteerResponse   *model.SegmentSteerResponse   `json:"steer_response,omitempty"`
	MessageResponse *model.SegmentMessageResponse `json:"message_response,omitempty"`
	TargetDrifted   bool                          `json:"target_drifted,omitempty"`
	DriftWarning    string                        `json:"drift_warning,omitempty"`
	RecordedAt      time.Time                     `json:"recorded_at"`
}

// FileSliceResult returns one bounded, on-demand chunk of a live file (P4-01 step 3).
type FileSliceResult struct {
	DiffSessionID  string `json:"diff_session_id"`
	FilePath       string `json:"file_path"`
	OffsetBytes    int64  `json:"offset_bytes"`
	LengthBytes    int64  `json:"length_bytes"`
	TotalBytes     int64  `json:"total_bytes"`
	HasMore        bool   `json:"has_more"`
	NextOffset     int64  `json:"next_offset"`
	Content        string `json:"content,omitempty"`
	Truncated      bool   `json:"truncated,omitempty"`
	IsBinary       bool   `json:"is_binary,omitempty"`
	IsMissing      bool   `json:"is_missing,omitempty"`
	DegradedReason string `json:"degraded_reason,omitempty"`
}

// DiffSliceResult returns one bounded, on-demand line window of an archived diff.
type DiffSliceResult struct {
	DiffSessionID string   `json:"diff_session_id"`
	FilePath      string   `json:"file_path"`
	StartLine     int      `json:"start_line"`
	EndLine       int      `json:"end_line"`
	TotalLines    int      `json:"total_lines"`
	HasMore       bool     `json:"has_more"`
	Lines         []string `json:"lines,omitempty"`
	Truncated     bool     `json:"truncated,omitempty"`
}

// DiffFreshnessReport compares an opened diff session against the live disk file
// and latest archived artifact version without modifying any file (V4-01).
type DiffFreshnessReport struct {
	DiffSessionID          string `json:"diff_session_id"`
	TaskID                 string `json:"task_id"`
	FilePath               string `json:"file_path"`
	Fresh                  bool   `json:"fresh"`
	DiskFileChanged        bool   `json:"disk_file_changed,omitempty"`
	DiskFileMissing        bool   `json:"disk_file_missing,omitempty"`
	ArtifactVersionChanged bool   `json:"artifact_version_changed,omitempty"`
	OpenedArtifactVersion  int    `json:"opened_artifact_version"`
	LatestArtifactVersion  int    `json:"latest_artifact_version"`
	OpenedSHA256           string `json:"opened_sha256,omitempty"`
	CurrentSHA256          string `json:"current_sha256,omitempty"`
	OldVsNewDiff           string `json:"old_vs_new_diff,omitempty"`
	CurrentDraftPreserved  bool   `json:"current_draft_preserved"`
	CurrentContentPreview  string `json:"current_content_preview,omitempty"`
	Guidance               string `json:"guidance,omitempty"`
}

// DiffWriteBackRequest submits an explicit version-checked write-back against an
// opened diff session. Stale versions or concurrent disk mutations are refused.
type DiffWriteBackRequest struct {
	DiffSessionID           string `json:"diff_session_id"`
	ExpectedArtifactVersion int    `json:"expected_artifact_version"`
	ExpectedFileSHA256      string `json:"expected_file_sha256"`
	ProposedContent         string `json:"proposed_content"`
	Reason                  string `json:"reason,omitempty"`
}

// DiffWriteConflict stores the preserved conflict state when stale write-back or
// concurrent file modification is detected (V4-01).
type DiffWriteConflict struct {
	ConflictID            string    `json:"conflict_id"`
	DiffSessionID         string    `json:"diff_session_id"`
	TaskID                string    `json:"task_id"`
	FilePath              string    `json:"file_path"`
	Reason                string    `json:"reason"`
	OpenedArtifactVersion int       `json:"opened_artifact_version"`
	LatestArtifactVersion int       `json:"latest_artifact_version"`
	OpenedSHA256          string    `json:"opened_sha256,omitempty"`
	CurrentSHA256         string    `json:"current_sha256,omitempty"`
	OpenedContent         string    `json:"-"`
	CurrentDiskContent    string    `json:"-"`
	ProposedContent       string    `json:"-"`
	OldVsNewDiff          string    `json:"old_vs_new_diff,omitempty"`
	CurrentVsProposedDiff string    `json:"current_vs_proposed_diff,omitempty"`
	Resolved              bool      `json:"resolved,omitempty"`
	ResolutionAction      string    `json:"resolution_action,omitempty"`
	CreatedAt             time.Time `json:"created_at"`
}

// DiffWriteBackResult reports the atomic outcome of AttemptDiffWriteBack (V4-01).
type DiffWriteBackResult struct {
	Applied               bool              `json:"applied"`
	Status                CollabWriteStatus `json:"status"`
	ConflictID            string            `json:"conflict_id,omitempty"`
	ConflictReason        string            `json:"conflict_reason,omitempty"`
	TaskID                string            `json:"task_id"`
	FilePath              string            `json:"file_path"`
	OpenedArtifactVersion int               `json:"opened_artifact_version"`
	LatestArtifactVersion int               `json:"latest_artifact_version"`
	OpenedSHA256          string            `json:"opened_sha256,omitempty"`
	CurrentSHA256         string            `json:"current_sha256,omitempty"`
	NewSHA256             string            `json:"new_sha256,omitempty"`
	CurrentDraftPreserved bool              `json:"current_draft_preserved"`
	OldVsNewDiff          string            `json:"old_vs_new_diff,omitempty"`
	CurrentVsProposedDiff string            `json:"current_vs_proposed_diff,omitempty"`
	UserMessage           string            `json:"user_message"`
	ResolutionOptions     []string          `json:"resolution_options,omitempty"`
}

// ChatReturnState captures chat scroll, draft, and composer focus so returning
// from Kanban deliverables in narrow or wide mode restores master's place (P4-01 step 1).
type ChatReturnState struct {
	ChatScrollRow        int    `json:"chat_scroll_row"`
	ChatFollowEnd        bool   `json:"chat_follow_end"`
	ChatDraft            string `json:"chat_draft"`
	ComposerFocused      bool   `json:"composer_focused"`
	ChatAttachmentsCount int    `json:"chat_attachments_count"`
}

// KanbanReturnState captures the selected card, scroll, filter draft, and focus
// so backing out of deliverables returns directly to the right card (P4-01 step 1).
type KanbanReturnState struct {
	SelectedTaskID       string  `json:"selected_task_id"`
	KanbanScrollY        float64 `json:"kanban_scroll_y"`
	KanbanFilterDraft    string  `json:"kanban_filter_draft"`
	FocusedCardElementID string  `json:"focused_card_element_id"`
}

// DeliverablesNavigationState exposes the live sub-view, narrow/wide viewport,
// focus ring, and saved return positions for keyboard/narrow-screen verification.
type DeliverablesNavigationState struct {
	SubView              string            `json:"sub_view"` // "cards" | "deliverables"
	ActiveTaskID         string            `json:"active_task_id,omitempty"`
	ActiveDiffSessionID  string            `json:"active_diff_session_id,omitempty"`
	ActiveTab            string            `json:"active_tab"` // "summary" | "diff" | "checks" | "artifacts"
	DiffScrollY          float64           `json:"diff_scroll_y"`
	DiffSliceStartLine   int               `json:"diff_slice_start_line"`
	FileSliceOffsetBytes int64             `json:"file_slice_offset_bytes"`
	ViewportWidth        int               `json:"viewport_width"`
	ViewportHeight       int               `json:"viewport_height"`
	NarrowMode           bool              `json:"narrow_mode"`
	NarrowShowingSide    bool              `json:"narrow_showing_side"`
	FocusedControlID     string            `json:"focused_control_id"`
	FocusableOrder       []string          `json:"focusable_order,omitempty"`
	ChatReturn           ChatReturnState   `json:"chat_return"`
	KanbanReturn         KanbanReturnState `json:"kanban_return"`
}

// KeyboardEventResult describes the exact focus/navigation effect of one key press.
type KeyboardEventResult struct {
	Key              string `json:"key"`
	Shift            bool   `json:"shift,omitempty"`
	Handled          bool   `json:"handled"`
	Action           string `json:"action,omitempty"`
	SubViewAfter     string `json:"sub_view_after"`
	FocusedAfter     string `json:"focused_after"`
	ReturnedToChat   bool   `json:"returned_to_chat,omitempty"`
	ReturnedToCards  bool   `json:"returned_to_cards,omitempty"`
	ActiveFileAfter  string `json:"active_file_after,omitempty"`
	SliceOffsetAfter int64  `json:"slice_offset_after,omitempty"`
}

// UIInteractionTraceEntry logs narrow-screen, keyboard, and focus transitions for V4-01 evidence.
type UIInteractionTraceEntry struct {
	Timestamp     time.Time `json:"timestamp"`
	Event         string    `json:"event"`
	ViewportWidth int       `json:"viewport_width"`
	NarrowMode    bool      `json:"narrow_mode"`
	SubView       string    `json:"sub_view"`
	FocusedID     string    `json:"focused_id"`
	Note          string    `json:"note,omitempty"`
}

// DeliverablesMetrics tracks cache reuse, zero re-execution, slice reads, conflict
// preservation, and external-tool degradation counters.
type DeliverablesMetrics struct {
	ArtifactStoreReads      int   `json:"artifact_store_reads"`
	CacheHits               int   `json:"cache_hits"`
	TaskExecutionsTriggered int   `json:"task_executions_triggered"` // invariant: always 0
	DiffSessionsOpened      int   `json:"diff_sessions_opened"`
	SliceReadsCount         int   `json:"slice_reads_count"`
	BytesReadTotal          int64 `json:"bytes_read_total"`
	WriteBackConflicts      int   `json:"write_back_conflicts"`
	CurrentDraftsPreserved  int   `json:"current_drafts_preserved"`
	WriteBackSaved          int   `json:"write_back_saved"`
	ExternalToolDegraded    int   `json:"external_tool_degraded"`
	FollowUpsSubmitted      int   `json:"follow_ups_submitted"`
	TakeoversInitiated      int   `json:"takeovers_initiated"`
}

// P401VerificationBoundary explicitly separates offline automated coverage from
// native desktop items marked 待实测 per D158.
type P401VerificationBoundary struct {
	OfflineVerified []string `json:"offline_verified"`
	PendingRealTest []string `json:"pending_real_test"`
	BoundaryNote    string   `json:"boundary_note"`
}

// BuildP401VerificationBoundary returns the explicit D158 scope declaration.
func BuildP401VerificationBoundary() P401VerificationBoundary {
	return P401VerificationBoundary{
		OfflineVerified: []string{
			"Reusing Kanban side WebView for real P3-04 worktree & non-Git deliverables (target, actual base, diffs, failed checks, artifact locations)",
			"Strict (TaskID, SourceSegmentID, ArtifactVersion, BaseCommit, FilePath) binding across same-named files from different tasks (V4-01)",
			"Cached/bound deliverable reopening without re-executing tasks or waking models",
			"Large-file chunked/on-demand slice reads, binary detection, missing-file degradation, and unavailable external tool fallback with preserved open-in-original-tool entry",
			"Concurrent file mutation & stale write-back protection preserving current draft and rendering old-vs-new diff",
			"Narrow-screen (460x780) & wide-screen (920x780) return position preservation (chat draft/scroll/composer focus + Kanban card selection/scroll/focus), keyboard navigation, and sanitized offline HTML/PNG renders",
		},
		PendingRealTest: []string{
			"待实测：真实桌面原生 WebView2/WKWebView/WebKitGTK 内联滚动与系统快捷键焦点同步",
			"待实测：真实操作系统拉起 VS Code / 系统默认外部程序打开目标路径与行号",
			"待实测：真实 ACP 底座登录态下的分叉段接管与实时流式返工闭环",
			"待实测：真实高分屏缩放（125%/150%/200%）与中文输入法组合态下的视觉截图复核",
		},
		BoundaryNote: "Per D158, automated offline tests and synthetic/isolated environments verify state machines, bindings, degradation, and offline rendering; real OS desktop/WebView/editor/ACP interactions remain marked 待实测 until verified on target machines.",
	}
}

// DeliverablesViewCommand represents an interactive WebView command targeting
// Kanban deliverables/diff inspection through the host-validated view binding.
type DeliverablesViewCommand struct {
	ViewID                  string `json:"view_id"`
	NavEpoch                uint64 `json:"nav_epoch"`
	Origin                  string `json:"origin"`
	ChannelToken            string `json:"channel_token"`
	Action                  string `json:"action"` // open_deliverables|open_diff|read_file_slice|read_diff_slice|open_external_tool|append_followup|takeover_diff_segment|direct_diff_message|back_to_cards|back_to_chat|switch_tab|relocate_latest|check_freshness|...
	TaskID                  string `json:"task_id,omitempty"`
	ArtifactVersion         int    `json:"artifact_version,omitempty"`
	FilePath                string `json:"file_path,omitempty"`
	DiffSessionID           string `json:"diff_session_id,omitempty"`
	ToolID                  string `json:"tool_id,omitempty"`
	Tab                     string `json:"tab,omitempty"`
	Text                    string `json:"text,omitempty"`
	Interrupt               bool   `json:"interrupt,omitempty"`
	OffsetBytes             int64  `json:"offset_bytes,omitempty"`
	LimitBytes              int64  `json:"limit_bytes,omitempty"`
	StartLine               int    `json:"start_line,omitempty"`
	MaxLines                int    `json:"max_lines,omitempty"`
	Line                    int    `json:"line,omitempty"`
	ExpectedControlVersion  *int64 `json:"expected_control_version,omitempty"`
	ExpectedVersion         *int   `json:"expected_version,omitempty"`
	Controller              string `json:"controller,omitempty"`
	Reason                  string `json:"reason,omitempty"`
	ExpectedArtifactVersion int    `json:"expected_artifact_version,omitempty"`
	ExpectedFileSHA256      string `json:"expected_file_sha256,omitempty"`
	ProposedContent         string `json:"proposed_content,omitempty"`
}

// KanbanDeliverablesOptions configures KanbanDeliverablesController.
type KanbanDeliverablesOptions struct {
	Provider                WorkCopyDeliverableProvider
	ToolLauncher            ExternalToolLauncher
	PreferredToolID         string
	LargeFileThresholdBytes int64
	DefaultSliceBytes       int64
	Now                     func() time.Time
}
