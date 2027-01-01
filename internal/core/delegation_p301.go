package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/storage"
)

const (
	// P301MockVerificationMode marks automated local mock-ACP validation per D158.
	P301MockVerificationMode = "mock_acp_local_only"
	// P301PendingRealDeviceStatus marks real login & harness-native tool boundaries per D158.
	P301PendingRealDeviceStatus = "待实测"
)

// TaskDelegationRequest describes a local ACP fork delegation from a parent segment's
// master anchor message into an isolated workspace directory and narrowed doro scope (D145, P3-01).
type TaskDelegationRequest struct {
	ParentSegmentID          string                            `json:"parent_segment_id,omitempty"`
	BranchRef                string                            `json:"branch_ref,omitempty"`
	TaskID                   string                            `json:"task_id,omitempty"`
	Title                    string                            `json:"title,omitempty"`
	Goal                     string                            `json:"goal,omitempty"`
	Constraints              []string                          `json:"constraints,omitempty"`
	AcceptanceCriteria       []string                          `json:"acceptance_criteria,omitempty"`
	AnchorMasterMsgID        string                            `json:"anchor_master_msg,omitempty"`
	WorkspaceID              string                            `json:"workspace_id,omitempty"`
	WorkspaceName            string                            `json:"workspace_name,omitempty"`
	WorkspaceDir             string                            `json:"workspace_dir,omitempty"`
	Harness                  model.HarnessKind                 `json:"harness,omitempty"`
	Model                    string                            `json:"model,omitempty"`
	Effort                   string                            `json:"effort,omitempty"`
	ExplicitMasterGrant      bool                              `json:"explicit_master_grant,omitempty"`
	ModelConstraints         *model.ModelInvocationConstraints `json:"model_constraints,omitempty"`
	RequestedScope           *model.SegmentScope               `json:"requested_scope,omitempty"`
	AllowFork                *bool                             `json:"allow_fork,omitempty"`
	ExpectedLoginFingerprint string                            `json:"expected_login_fingerprint,omitempty"`
}

// DriverProcessSlotInfo records the authoritative runtime driver process/slot registration
// separately from TaskID, AttemptID, BranchRef, and SegmentID (P3-01 step 2).
type DriverProcessSlotInfo struct {
	SlotID              string                 `json:"slot_id"`
	PID                 int                    `json:"pid,omitempty"` // 0 for in-memory mock ACP drivers; populated for real stdio subprocesses
	SegmentID           string                 `json:"segment_id"`
	AttemptID           string                 `json:"attempt_id,omitempty"`
	ACPSessionID        string                 `json:"acp_session_id,omitempty"`
	Harness             model.HarnessKind      `json:"harness,omitempty"`
	RequestedModel      string                 `json:"requested_model,omitempty"`
	ActualModel         string                 `json:"actual_model,omitempty"`
	ActualEffort        string                 `json:"actual_effort,omitempty"`
	WorkspaceDir        string                 `json:"workspace_dir,omitempty"`
	LoginEnvFingerprint string                 `json:"login_env_fingerprint,omitempty"`
	Capabilities        acpclient.Capabilities `json:"capabilities"`
	ForkMethod          ForkPreparationMethod  `json:"fork_method,omitempty"`
	Alive               bool                   `json:"alive"`
	InFlight            bool                   `json:"in_flight,omitempty"`
	TurnPhase           model.TurnPhase        `json:"turn_phase,omitempty"`
	VerificationStatus  string                 `json:"verification_status,omitempty"`
	VerificationReason  string                 `json:"verification_reason,omitempty"`
}

// DelegationRegistration exposes the 5 separately registered authoritative identities for
// a delegated local ACP task run: TaskID, AttemptID (+Epoch), BranchRef, SegmentID, and DriverSlot.
type DelegationRegistration struct {
	TaskID        string                `json:"task_id"`
	AttemptID     string                `json:"attempt_id,omitempty"`
	AttemptEpoch  uint64                `json:"attempt_epoch,omitempty"`
	BranchRef     string                `json:"branch_ref,omitempty"`
	FullBranchRef string                `json:"full_branch_ref,omitempty"`
	SegmentID     string                `json:"segment_id,omitempty"`
	DriverSlot    DriverProcessSlotInfo `json:"driver_slot"`
}

// VerificationBoundaryNote explicitly separates mock-verified local Core/ACP behavior from
// real-device login & harness-native tool boundaries that remain 待实测 per D158.
type VerificationBoundaryNote struct {
	Mode                       string                          `json:"mode"`
	RealACPLoginStatus         string                          `json:"real_acp_login_status"`
	HarnessNativeToolsStatus   string                          `json:"harness_native_tools_status"`
	HarnessNativeToolsBoundary string                          `json:"harness_native_tools_boundary"`
	SameAccountBoundary        model.SameAccountBoundaryReport `json:"same_account_boundary"`
}

// TaskDelegationResult reports either an active delegated task segment with its 5 separate
// registrations or an explicit waiting state when the harness is unauthenticated, unavailable,
// or experienced a combination/policy change (P3-01, V3-01).
type TaskDelegationResult struct {
	Delegated             bool                     `json:"delegated"`
	Waiting               bool                     `json:"waiting,omitempty"`
	WaitingCode           string                   `json:"waiting_code,omitempty"`
	WaitingReason         string                   `json:"waiting_reason,omitempty"`
	Registration          DelegationRegistration   `json:"registration"`
	Task                  model.ManagedTask        `json:"task"`
	Attempt               *model.TaskAttempt       `json:"attempt,omitempty"`
	Segment               *model.SegmentNode       `json:"segment,omitempty"`
	Branch                *model.BranchRefState    `json:"branch,omitempty"`
	Grant                 *SegmentAttemptGrant     `json:"-"`
	AnchorMasterMsgID     string                   `json:"anchor_master_msg_id,omitempty"`
	AnchorMasterText      string                   `json:"anchor_master_text,omitempty"`
	ForkBrief             string                   `json:"fork_brief,omitempty"`
	WakeupPrompt          string                   `json:"wakeup_prompt,omitempty"`
	VisibleDorothyActions []model.ActionName       `json:"visible_dorothy_actions,omitempty"`
	MarkdownPath          string                   `json:"markdown_path,omitempty"`
	Boundary              VerificationBoundaryNote `json:"boundary"`
}

// DelegationMergeReceipt captures the verifiable receipt produced when a sealed task
// segment's handoff block is dynamically merged back into its parent/main line (D161, P3-01).
type DelegationMergeReceipt struct {
	SourceSegmentID      string    `json:"source_segment_id"`
	TargetSegmentID      string    `json:"target_segment_id"`
	TargetBranchRef      string    `json:"target_branch_ref"`
	Mode                 string    `json:"mode"` // "hot_merge" or "rotate_merge"
	RotatedFromSegmentID string    `json:"rotated_from_segment_id,omitempty"`
	HandoffRef           string    `json:"handoff_ref"`
	HandoffSource        string    `json:"handoff_source,omitempty"`
	MergeMessageID       string    `json:"merge_message_id,omitempty"`
	Summary              string    `json:"summary,omitempty"`
	Artifacts            []string  `json:"artifacts,omitempty"`
	MergedAt             time.Time `json:"merged_at,omitempty"`
}

// DelegationCompletionRequest requests sealing a delegated task segment (reusing its existing
// sealed handoff if already sealed) and dynamically merging it into TargetRef (default "main").
type DelegationCompletionRequest struct {
	TaskID          string   `json:"task_id"`
	AttemptID       string   `json:"attempt_id,omitempty"`
	Epoch           uint64   `json:"epoch,omitempty"`
	TargetRef       string   `json:"target_ref,omitempty"`
	Summary         string   `json:"summary,omitempty"`
	Artifacts       []string `json:"artifacts,omitempty"`
	ForceCheckpoint bool     `json:"force_checkpoint,omitempty"`
	ForceRotate     bool     `json:"force_rotate,omitempty"`
	CompleteTask    bool     `json:"complete_task,omitempty"`
}

// DelegationCompletionResult returns the updated single task card, completed attempt,
// sealed segment, dynamic merge response, and structured merge receipt.
type DelegationCompletionResult struct {
	Task          model.ManagedTask          `json:"task"`
	Attempt       *model.TaskAttempt         `json:"attempt,omitempty"`
	SealedSegment model.SegmentNode          `json:"sealed_segment"`
	Merge         model.SegmentMergeResponse `json:"merge"`
	Receipt       DelegationMergeReceipt     `json:"receipt"`
	Boundary      VerificationBoundaryNote   `json:"boundary"`
}

// DelegationReconnectSnapshot provides full client-detach/reconnect continuity verification
// for a delegated task without triggering model inference or mutating task/branch state (P3-01 step 3).
type DelegationReconnectSnapshot struct {
	CoreInstanceID          string                   `json:"core_instance_id"`
	CoreRunning             bool                     `json:"core_running"`
	ConnectedClients        int                      `json:"connected_clients"`
	Registration            DelegationRegistration   `json:"registration"`
	Task                    model.ManagedTask        `json:"task"`
	Attempts                []model.TaskAttempt      `json:"attempts"`
	Segment                 model.SegmentNode        `json:"segment"`
	Branch                  model.BranchRefState     `json:"branch"`
	ReportedHarness         model.HarnessKind        `json:"reported_harness,omitempty"`
	ReportedModel           string                   `json:"reported_model,omitempty"`
	ReportedEffort          string                   `json:"reported_effort,omitempty"`
	ModelVerificationStatus string                   `json:"model_verification_status,omitempty"`
	WorkspaceID             string                   `json:"workspace_id,omitempty"`
	WorkspaceDir            string                   `json:"workspace_dir,omitempty"`
	VisibleDorothyActions   []model.ActionName       `json:"visible_dorothy_actions"`
	MarkdownPath            string                   `json:"markdown_path,omitempty"`
	HasHandoffBlock         bool                     `json:"has_handoff_block"`
	Messages                []model.HistoryMessage   `json:"messages"`
	Handoff                 *model.SegmentHandoff    `json:"handoff,omitempty"`
	MergeReceipt            *DelegationMergeReceipt  `json:"merge_receipt,omitempty"`
	WaitingReason           string                   `json:"waiting_reason,omitempty"`
	Boundary                VerificationBoundaryNote `json:"boundary"`
}

// BuildVerificationBoundaryNote returns the explicit D158 boundary note distinguishing
// local mock-ACP validation from real-device login and harness-native tools (待实测).
func (e *Engine) BuildVerificationBoundaryNote() VerificationBoundaryNote {
	return VerificationBoundaryNote{
		Mode:                       P301MockVerificationMode,
		RealACPLoginStatus:         P301PendingRealDeviceStatus,
		HarnessNativeToolsStatus:   P301PendingRealDeviceStatus,
		HarnessNativeToolsBoundary: "dorothy segment scope restricts Dorothy managed actions only; harness-native shell, filesystem tools, and native subagents are governed by the harness/OS and remain 待实测 on real devices (D158).",
		SameAccountBoundary:        InspectSameAccountBoundary(e.ipcPath),
	}
}

// InspectDriverSlot returns the authoritative driver process/slot registration for segmentID,
// combining live slot runtime state with persisted SegmentNode metadata.
func (e *Engine) InspectDriverSlot(segmentID string) (DriverProcessSlotInfo, bool) {
	segID := strings.TrimSpace(segmentID)
	if segID == "" {
		return DriverProcessSlotInfo{}, false
	}

	var node model.SegmentNode
	var hasNode bool
	if e.store != nil {
		if n, ok, err := e.store.GetSegmentNode(segID); err == nil && ok {
			node = n
			hasNode = true
		}
	}

	e.slotsMu.RLock()
	slot, hasSlot := e.slots[segID]
	e.slotsMu.RUnlock()

	if !hasNode && !hasSlot {
		return DriverProcessSlotInfo{}, false
	}

	info := DriverProcessSlotInfo{
		SlotID:             "slot:" + segID,
		SegmentID:          segID,
		ACPSessionID:       node.ACPSessionID,
		Harness:            firstNonEmptyHarness(node.ActualHarness, node.Harness),
		RequestedModel:     firstNonEmptyString(node.RequestedModel, node.Model),
		ActualModel:        firstNonEmptyString(node.ActualModel, node.Model),
		ActualEffort:       firstNonEmptyString(node.ActualEffort, node.RequestedEffort),
		WorkspaceDir:       node.WorkspaceDir,
		VerificationStatus: node.ModelVerificationStatus,
		VerificationReason: node.ModelVerificationReason,
		TurnPhase:          model.TurnPhaseIdle,
	}

	// Check persisted ForkMethod meta first so native_fork survives slot close and Core restart.
	if e.store != nil {
		var savedMethod ForkPreparationMethod
		if found, mErr := e.store.GetMetaJSON("p301:fork_method:"+segID, &savedMethod); mErr == nil && found && savedMethod != "" {
			info.ForkMethod = savedMethod
		}
	}

	if hasSlot && slot != nil {
		slot.stateMu.RLock()
		client := slot.acpClient
		info.AttemptID = slot.attemptID
		if strings.TrimSpace(slot.acpSessionID) != "" {
			info.ACPSessionID = slot.acpSessionID
		}
		info.InFlight = slot.inFlight
		if slot.turnPhase != "" {
			info.TurnPhase = slot.turnPhase
		}
		nativeForked := slot.nativeForked
		slot.stateMu.RUnlock()

		if client != nil {
			info.Alive = client.Alive()
			info.Capabilities = client.Capabilities()
			if mp, ok := client.(acpclient.SessionMetadataProvider); ok {
				meta := mp.SessionMetadata()
				if strings.TrimSpace(meta.CurrentModel) != "" {
					info.ActualModel = strings.TrimSpace(meta.CurrentModel)
				}
				if strings.TrimSpace(meta.CurrentEffort) != "" {
					info.ActualEffort = strings.TrimSpace(meta.CurrentEffort)
				}
				if strings.TrimSpace(meta.LoginEnvFingerprint) != "" {
					info.LoginEnvFingerprint = strings.TrimSpace(meta.LoginEnvFingerprint)
				}
			}
		}

		if info.ForkMethod == "" {
			if nativeForked {
				info.ForkMethod = ForkMethodNativeACPFork
			} else if hasNode && node.ParentSegmentID != "" && e.store != nil {
				if pNode, okP, pErr := e.store.GetSegmentNode(node.ParentSegmentID); pErr == nil && okP {
					cfg := e.getConfig()
					pH := firstNonEmptyHarness(pNode.ActualHarness, pNode.Harness, cfg.Harness.Kind)
					pM := firstNonEmptyString(pNode.ActualModel, pNode.Model, cfg.Harness.Model)
					cH := firstNonEmptyHarness(node.RequestedHarness, node.Harness, cfg.Harness.Kind)
					cM := firstNonEmptyString(node.RequestedModel, node.Model, cfg.Harness.Model)
					if pH == cH && pM == cM {
						info.ForkMethod = ForkMethodPrefixReplay
					} else {
						info.ForkMethod = ForkMethodCrossModelWakeup
					}
				}
			}
		}
	}

	return info, true
}

// DelegateTaskFork orchestrates an end-to-end local ACP task-fork delegation (D145, P3-01, V3-01):
//  1. Resolves isolated workspace & parent master anchor message (preserving anchor text verbatim).
//  2. Creates or reuses a single stable ManagedTask card (never duplicating cards on retry/rotation).
//  3. Builds a scoped fork-brief delivering only target, constraints, workspace dir, acceptance criteria,
//     and verbatim anchor reference.
//  4. Evaluates availability, policy, and live actual-model/login-fingerprint verification; on
//     unauthenticated harness, unavailable driver, or combination change, records an explicit waiting
//     reason on the task without silently switching harnesses.
//  5. Forks via ForkSegmentLossless (same-model native session/fork, same-model prefix replay, or
//     cross-model 3-tense wakeup) and separately registers TaskID, TaskAttempt (+Epoch), BranchRef,
//     SegmentID, and live DriverSlot.
func (e *Engine) DelegateTaskFork(
	ctx context.Context,
	caller model.CallerIdentity,
	req TaskDelegationRequest,
) (TaskDelegationResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return TaskDelegationResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	if e.standalone {
		return TaskDelegationResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "unavailable_in_standalone", Message: ErrStandaloneInference.Error()}
	}

	// Serialize concurrent delegations targeting the same TaskID so branch refs and
	// attempt transitions cannot race or leave orphaned active attempts.
	if tid := strings.TrimSpace(req.TaskID); tid != "" {
		unlock := lockP301TaskDelegation(e.getConfig().DataDir, tid)
		defer unlock()
	}

	boundary := e.BuildVerificationBoundaryNote()

	parentRefOrID := strings.TrimSpace(req.ParentSegmentID)
	if parentRefOrID == "" {
		if caller.Kind == model.CallerSegmentAttempt && caller.SegmentID != "" {
			parentRefOrID = caller.SegmentID
		} else {
			parentRefOrID = "main"
		}
	}
	parentNode, parentBr, err := e.store.ResolveSegmentOrRef(parentRefOrID)
	if err != nil {
		return TaskDelegationResult{}, translateStorageError(err)
	}
	if parentNode.Role == model.SegmentRoleDream || parentBr.ReadOnly {
		return TaskDelegationResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "dream_readonly",
			Message: "cannot delegate from read-only dream segment",
		}
	}
	isMaster := caller.Kind == model.CallerOwnerClient || (!e.standalone && caller.Kind == model.CallerLocalCLI)
	if parentTakenOver, _ := segmentTakenOverState(parentBr, parentNode); parentTakenOver && !isMaster {
		return TaskDelegationResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "takeover_active",
			Message: fmt.Sprintf("parent branch %q is taken over by master; automatic delegation is paused", parentBr.Ref),
		}
	}

	// Compute effective parent scope ceiling upfront (mirroring ForkSegmentWithGrant) so ALL
	// caller, task, workspace, and branch checks fail closed BEFORE any filesystem or DB side effect.
	effectiveParentScope := parentNode.Scope
	if effectiveParentScope.Role == "" {
		effectiveParentScope = model.DefaultSegmentScope(parentNode.Role, parentNode.WorkspaceID, parentNode.TaskID)
	}
	switch caller.Kind {
	case model.CallerSegmentAttempt:
		if !caller.Scope.AllowFork {
			return TaskDelegationResult{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "fork_forbidden",
				Message: fmt.Sprintf("segment %q is not permitted to delegate/fork child segments", caller.SegmentID),
			}
		}
		if caller.Scope.IsProjectRestricted() && parentNode.WorkspaceID != "" && !caller.Scope.AllowsProject(parentNode.WorkspaceID) {
			return TaskDelegationResult{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "workspace_out_of_scope",
				Message: fmt.Sprintf("parent segment %q workspace %q is outside caller scope", parentNode.SegmentID, parentNode.WorkspaceID),
			}
		}
		effectiveParentScope = model.AttenuateSegmentScope(caller.Scope, effectiveParentScope, caller.SegmentID)
	case model.CallerAppView, model.CallerReflexRule:
		if ws := strings.TrimSpace(caller.Workspace); ws != "" {
			if !e.callerAllowsWorkspace(caller, parentNode.WorkspaceID) {
				return TaskDelegationResult{}, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "workspace_out_of_scope",
					Message: fmt.Sprintf("parent segment %q workspace %q is outside caller workspace %q", parentNode.SegmentID, parentNode.WorkspaceID, ws),
				}
			}
			callerCeiling := model.DefaultSegmentScope(model.SegmentRoleBranch, ws, "")
			effectiveParentScope = model.AttenuateSegmentScope(callerCeiling, effectiveParentScope, parentNode.SegmentID)
		}
	}
	if parentNode.WorkspaceID != "" && !e.callerAllowsWorkspace(caller, parentNode.WorkspaceID) {
		return TaskDelegationResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("parent segment %q workspace %q is outside caller scope", parentNode.SegmentID, parentNode.WorkspaceID),
		}
	}

	wsID := strings.TrimSpace(req.WorkspaceID)
	wsDir := strings.TrimSpace(req.WorkspaceDir)
	isUnrestricted := e.callerAllowsWorkspace(caller, "__unrestricted_probe__")
	reqTaskID := strings.TrimSpace(req.TaskID)

	// Pre-authorize existing task binding (if req.TaskID is supplied) BEFORE touching filesystem or creating state.
	var existingTaskPriorSegID string
	var existingTaskFound bool
	var existingTask model.ManagedTask
	if reqTaskID != "" {
		if caller.Kind == model.CallerSegmentAttempt && caller.Scope.TaskID != "" && reqTaskID != caller.Scope.TaskID {
			return TaskDelegationResult{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "task_out_of_scope",
				Message: fmt.Sprintf("caller bound to task %q cannot delegate for task %q", caller.Scope.TaskID, reqTaskID),
			}
		}
		tRec, found, tErr := e.loadTaskAuthoritative(reqTaskID)
		if tErr != nil {
			return TaskDelegationResult{}, translateStorageError(tErr)
		}
		if found {
			existingTask = tRec
			existingTaskFound = true
			if !e.taskAllowedForCaller(caller, tRec, "") {
				return TaskDelegationResult{}, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "workspace_out_of_scope",
					Message: fmt.Sprintf("task %q belongs to workspace %q outside caller scope", tRec.ID, tRec.Workspace),
				}
			}
			if tRec.Status == "completed" || tRec.Status == "cancelled" {
				return TaskDelegationResult{}, &ActionExecError{
					Status:  http.StatusConflict,
					Code:    "task_terminal",
					Message: fmt.Sprintf("task %q is already %s", tRec.ID, tRec.Status),
				}
			}
			if wsID != "" && tRec.Workspace != "" && wsID != tRec.Workspace {
				return TaskDelegationResult{}, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "workspace_out_of_scope",
					Message: fmt.Sprintf("task %q belongs to workspace %q, not %q", tRec.ID, tRec.Workspace, wsID),
				}
			}
			if wsID == "" && tRec.Workspace != "" {
				wsID = tRec.Workspace
			}
			if tRec.ActiveAttemptID != "" {
				if prevAtt, okPrev, pErr := e.store.GetTaskAttempt(tRec.ActiveAttemptID); pErr == nil && okPrev && !prevAtt.Status.IsTerminal() {
					existingTaskPriorSegID = strings.TrimSpace(prevAtt.SegmentID)
				}
			}
		}
	}

	// Fall back workspace ID from parent or caller when omitted (matching ForkSegmentWithGrant),
	// then enforce workspace + parent scope authorization BEFORE any os.MkdirAll or task creation.
	if wsID == "" {
		wsID = strings.TrimSpace(parentNode.WorkspaceID)
	}
	if wsID == "" {
		wsID = strings.TrimSpace(caller.Workspace)
	}
	if wsID != "" && !e.callerAllowsWorkspace(caller, wsID) {
		return TaskDelegationResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("target workspace %q is outside caller scope", wsID),
		}
	}
	isOwnUnboundTask := caller.Kind == model.CallerSegmentAttempt && caller.Scope.TaskID != "" && caller.Scope.TaskID == reqTaskID &&
		existingTaskFound && strings.TrimSpace(existingTask.Workspace) == "" && strings.TrimSpace(parentNode.WorkspaceID) == ""
	if (!isOwnUnboundTask || wsID != "") && !e.callerAllowsWorkspace(caller, wsID) {
		return TaskDelegationResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("cannot delegate into workspace %q outside caller scope", wsID),
		}
	}
	isUnboundMasterFork := (isMaster || (caller.Kind == model.CallerSegmentAttempt && caller.Scope.Role == model.SegmentRoleMain && !caller.Scope.IsProjectRestricted())) &&
		wsID == "" && strings.TrimSpace(parentNode.WorkspaceID) == "" && len(effectiveParentScope.AllowedProjects) == 0
	if ((!isOwnUnboundTask && !isUnboundMasterFork) || wsID != "") && effectiveParentScope.IsProjectRestricted() && !effectiveParentScope.AllowsProject(wsID) {
		return TaskDelegationResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("cannot delegate into workspace %q outside parent scope %v", wsID, effectiveParentScope.AllowedProjects),
		}
	}
	if wsDir != "" && wsID == "" && !isUnrestricted {
		return TaskDelegationResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: "workspace-restricted caller cannot bind arbitrary workspace_dir",
		}
	}

	// Pre-validate explicit target BranchRef BEFORE any filesystem or task-card mutation.
	if rawRef := strings.TrimSpace(req.BranchRef); rawRef != "" {
		normRef := model.NormalizeBranchRef(rawRef)
		if normRef == "main" {
			return TaskDelegationResult{}, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "active_fork_cannot_replace_main",
				Message: "active delegation cannot replace foreground refs/heads/main; use task/* ref",
			}
		}
		if normRef == "dream" {
			return TaskDelegationResult{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "dream_readonly",
				Message: "cannot delegate onto read-only refs/dream",
			}
		}
		if existingBr, exists, bErr := e.store.GetBranch(normRef); bErr == nil && exists {
			if existingBr.ReadOnly {
				return TaskDelegationResult{}, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "dream_readonly",
					Message: fmt.Sprintf("branch %q is read-only", normRef),
				}
			}
			if existingBr.TakenOver && !isMaster {
				return TaskDelegationResult{}, &ActionExecError{
					Status:  http.StatusConflict,
					Code:    "takeover_active",
					Message: fmt.Sprintf("branch %q is currently taken over by master", normRef),
				}
			}
			if !e.callerAllowsWorkspace(caller, existingBr.WorkspaceID) {
				return TaskDelegationResult{}, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "workspace_out_of_scope",
					Message: fmt.Sprintf("existing branch %q workspace %q is outside caller scope", normRef, existingBr.WorkspaceID),
				}
			}
			if existingBr.HeadSegmentID != "" {
				if existingHead, okHead, hErr := e.store.GetSegmentNode(existingBr.HeadSegmentID); hErr == nil && okHead {
					if mutErr := e.callerCanMutateSegment(caller, existingHead, existingBr); mutErr != nil {
						return TaskDelegationResult{}, mutErr
					}
				}
			}
		}
	}

	if wsID != "" {
		ws, found, wErr := e.store.GetWorkspace(wsID)
		if wErr != nil {
			return TaskDelegationResult{}, translateStorageError(wErr)
		}
		if !found && !isUnrestricted {
			return TaskDelegationResult{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "workspace_out_of_scope",
				Message: fmt.Sprintf("workspace %q is not registered in caller scope", wsID),
			}
		}
		if found && strings.TrimSpace(ws.RootPath) != "" {
			if wsDir != "" {
				verifiedDir, ok := isPathWithinWorkspaceRoot(ws.RootPath, wsDir)
				if !ok {
					return TaskDelegationResult{}, &ActionExecError{
						Status:  http.StatusForbidden,
						Code:    "workspace_out_of_scope",
						Message: fmt.Sprintf("workspace_dir %q lies outside registered root %q for workspace %q", wsDir, ws.RootPath, wsID),
					}
				}
				wsDir = verifiedDir
			} else {
				wsDir = ws.RootPath
			}
		}
	}
	if wsDir != "" {
		if mkErr := os.MkdirAll(wsDir, 0o755); mkErr != nil {
			return TaskDelegationResult{}, &ActionExecError{
				Status:  http.StatusBadRequest,
				Code:    "workspace_dir_invalid",
				Message: fmt.Sprintf("create workspace dir %q: %v", wsDir, mkErr),
			}
		}
		if wsID == "" {
			ws, _, wErr := e.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
				RootPath: wsDir,
				Name:     strings.TrimSpace(req.WorkspaceName),
			})
			if wErr != nil {
				return TaskDelegationResult{}, translateStorageError(wErr)
			}
			wsID = ws.ID
			wsDir = ws.RootPath
		} else if abs, absErr := filepath.Abs(wsDir); absErr == nil {
			wsDir = filepath.Clean(abs)
		}
	}
	if wsDir == "" {
		wsDir = firstNonEmptyString(parentNode.WorkspaceDir, e.getConfig().WorkspaceDir)
	}

	// Resolve master anchor message verbatim from parent segment's Markdown archive.
	anchorID, anchorText, forkFromID := e.resolveMasterAnchorMessage(parentNode, req.AnchorMasterMsgID)

	cfg := e.getConfig()
	parentHarness := firstNonEmptyHarness(parentNode.ActualHarness, parentNode.Harness, cfg.Harness.Kind)
	parentModel := firstNonEmptyString(parentNode.ActualModel, parentNode.Model, cfg.Harness.Model)
	targetHarness := firstNonEmptyHarness(req.Harness, parentHarness)
	targetModel := firstNonEmptyString(strings.TrimSpace(req.Model), parentModel)

	// Load existing ManagedTask card or create a single authoritative ManagedTask card.
	task, execErr := e.ensureDelegationTask(caller, req, parentNode, wsID, wsDir, anchorID, targetHarness, targetModel)
	if execErr != nil {
		return TaskDelegationResult{}, execErr
	}
	if wsID == "" && task.Workspace != "" {
		wsID = task.Workspace
	}
	if wsDir == "" && task.WorktreePath != "" {
		wsDir = task.WorktreePath
	}
	if anchorID == "" && task.AnchorMasterMsgID != "" {
		anchorID = task.AnchorMasterMsgID
	}

	forkBrief := formatDelegationForkBrief(task, req, wsID, wsDir, anchorID, anchorText)

	return e.executeDelegationPipeline(ctx, caller, delegationPipelineParams{
		req:                    req,
		parentNode:             parentNode,
		task:                   task,
		workspaceID:            wsID,
		workspaceDir:           wsDir,
		anchorID:               anchorID,
		anchorText:             anchorText,
		forkFromID:             forkFromID,
		forkBrief:              forkBrief,
		targetHarness:          targetHarness,
		targetModel:            targetModel,
		boundary:               boundary,
		existingTaskPriorSegID: existingTaskPriorSegID,
	})
}

type delegationPipelineParams struct {
	req                    TaskDelegationRequest
	parentNode             model.SegmentNode
	task                   model.ManagedTask
	workspaceID            string
	workspaceDir           string
	worktreeLeaseID        string
	anchorID               string
	anchorText             string
	forkFromID             string
	forkBrief              string
	targetHarness          model.HarnessKind
	targetModel            string
	boundary               VerificationBoundaryNote
	existingTaskPriorSegID string
	onRollback             func()
	afterAttemptCreated    func(updatedTask model.ManagedTask, att model.TaskAttempt, childNode model.SegmentNode) (rollbackReason string, err *ActionExecError)
}

func (e *Engine) executeDelegationPipeline(
	ctx context.Context,
	caller model.CallerIdentity,
	p delegationPipelineParams,
) (TaskDelegationResult, *ActionExecError) {
	req := p.req
	parentNode := p.parentNode
	task := p.task
	wsID := p.workspaceID
	wsDir := p.workspaceDir
	anchorID := p.anchorID
	anchorText := p.anchorText
	forkFromID := p.forkFromID
	forkBrief := p.forkBrief
	targetHarness := p.targetHarness
	targetModel := p.targetModel
	boundary := p.boundary
	cfg := e.getConfig()

	recordWaiting := func(waitCode, waitReason string) (TaskDelegationResult, *ActionExecError) {
		if p.onRollback != nil {
			p.onRollback()
		}
		reason := strings.TrimSpace(waitReason)
		if reason == "" {
			reason = waitCode
		}
		fullWait := waitCode + ": " + reason
		if strings.HasPrefix(reason, waitCode+":") {
			fullWait = reason
		}
		parked, uErr := e.store.UpdateTaskWithVersion(task.ID, nil, "core:delegation-wait", func(t *model.ManagedTask) error {
			if t.Status == "completed" || t.Status == "cancelled" {
				return storage.ErrTaskTerminal
			}
			t.Status = "blocked"
			t.WaitingReason = fullWait
			t.FailureReason = reason
			t.AvailableActions = model.ComputeTaskAvailableActions(*t)
			return nil
		})
		if uErr != nil {
			return TaskDelegationResult{}, translateStorageError(uErr)
		}
		task = parked
		e.syncTaskCache(task)
		e.broadcastTaskChanged(task)
		return TaskDelegationResult{
			Delegated:         false,
			Waiting:           true,
			WaitingCode:       waitCode,
			WaitingReason:     fullWait,
			Registration:      DelegationRegistration{TaskID: task.ID},
			Task:              task,
			AnchorMasterMsgID: anchorID,
			AnchorMasterText:  anchorText,
			ForkBrief:         forkBrief,
			Boundary:          boundary,
		}, nil
	}

	// Pre-launch Gate 1: Explicit harness availability waiting reasons (unauthenticated / unavailable / quota).
	if avail, availReason, ok := e.GetHarnessAvailability(string(targetHarness)); ok {
		switch avail {
		case model.AvailabilityUnauthenticated:
			return recordWaiting("harness_unauthenticated", firstNonEmptyString(availReason, fmt.Sprintf("harness %q is not authenticated; login required (real login verification: %s)", targetHarness, P301PendingRealDeviceStatus)))
		case model.AvailabilityNotInstalled, model.AvailabilityUnreachable:
			return recordWaiting("driver_unavailable", firstNonEmptyString(availReason, fmt.Sprintf("harness %q is %s", targetHarness, avail)))
		case model.AvailabilityQuotaExhausted:
			return recordWaiting("quota_exhausted", firstNonEmptyString(availReason, fmt.Sprintf("harness %q quota exhausted", targetHarness)))
		case model.AvailabilityPolicyBlocked:
			return recordWaiting("combination_changed", firstNonEmptyString(availReason, fmt.Sprintf("harness %q blocked by policy", targetHarness)))
		}
	}

	// Pre-launch Gate 2: P2-08 per-harness & autonomous model policy check before touching any driver.
	branchRef := strings.TrimSpace(req.BranchRef)
	if branchRef == "" {
		seq := task.AttemptCount + 1
		for {
			cand := fmt.Sprintf("task/%s-att-%d", task.ID, seq)
			if _, exists, _ := e.store.GetBranch(model.NormalizeBranchRef(cand)); !exists {
				branchRef = cand
				break
			}
			seq++
		}
	}
	forkReq := model.SegmentForkRequest{
		ParentSegmentID:     parentNode.SegmentID,
		BranchRef:           branchRef,
		Role:                model.SegmentRoleTask,
		ForkFromMsgID:       forkFromID,
		AnchorMasterMsgID:   anchorID,
		Brief:               forkBrief,
		WorkspaceID:         wsID,
		WorkspaceDir:        wsDir,
		TaskID:              task.ID,
		Harness:             targetHarness,
		Model:               targetModel,
		ExplicitMasterGrant: req.ExplicitMasterGrant,
		Constraints:         firstNonNilConstraints(req.ModelConstraints, task.ModelConstraints),
		RequestedScope:      req.RequestedScope,
		AllowFork:           req.AllowFork,
	}

	forkPurpose, oneShotGrant := e.resolveForkPolicy(caller, forkReq, model.SegmentRoleTask, targetHarness, targetModel)
	preDec := e.EvaluateModelInvocation(string(targetHarness), targetModel, forkPurpose, oneShotGrant, "", task.ID, forkReq.Constraints)
	if !preDec.Allowed {
		waitCode := "combination_changed"
		if preDec.Code == "model_autonomous_forbidden" || preDec.Code == "model_policy_blocked" {
			waitCode = preDec.Code
		}
		return recordWaiting(waitCode, preDec.Reason)
	}

	// Ensure AuthRegistry's nextAttempt counter is ahead of all persisted att-* IDs so
	// childGrant.AttemptID can be reused directly as the authoritative TaskAttempt.ID without
	// colliding after Core restarts.
	e.syncAuthAttemptSeqFromStore()

	// Capture rollback snapshot before launching the isolated ACP child driver.
	prevBr, prevBrExisted, _ := e.store.GetBranch(model.NormalizeBranchRef(branchRef))
	prevTask := task

	// Launch lossless fork (Path A native session/fork, Path B prefix replay, or Path C cross-model wakeup).
	forkRes, fErr := e.ForkSegmentLossless(ctx, caller, forkReq)
	if fErr != nil {
		waitCode, waitReason, isWaitable := e.classifyDelegationLaunchError(targetHarness, fErr)
		if !isWaitable {
			if p.onRollback != nil {
				p.onRollback()
			}
			return TaskDelegationResult{}, fErr
		}
		return recordWaiting(waitCode, waitReason)
	}

	childNode := forkRes.Fork.Segment
	childBr := forkRes.Fork.Branch
	childGrant := forkRes.Grant

	// Apply explicit requested effort on the forked ACP session when supported.
	reqEffort := strings.TrimSpace(req.Effort)

	// Post-launch Gate 3: Verify ACTUAL reported model & login environment fingerprint before
	// registering the attempt or accepting any turn (catches silent fallback / combination changes).
	slotInfo, _ := e.InspectDriverSlot(childNode.SegmentID)
	var actualModel, actualEffort, loginFP string
	var hasMeta bool
	e.slotsMu.RLock()
	childSlot := e.slots[childNode.SegmentID]
	e.slotsMu.RUnlock()
	if childSlot != nil {
		childSlot.stateMu.RLock()
		c := childSlot.acpClient
		slotSessionID := childSlot.acpSessionID
		childSlot.stateMu.RUnlock()
		if c != nil {
			if reqEffort != "" {
				if setter, ok := c.(acpclient.EffortSetter); ok {
					_ = setter.SetEffort(ctx, firstNonEmptyString(forkRes.ACPSessionID, slotSessionID), reqEffort)
				}
			}
			if mp, ok := c.(acpclient.SessionMetadataProvider); ok {
				hasMeta = true
				meta := mp.SessionMetadata()
				actualModel = strings.TrimSpace(meta.CurrentModel)
				actualEffort = strings.TrimSpace(meta.CurrentEffort)
				loginFP = strings.TrimSpace(meta.LoginEnvFingerprint)
			}
		}
	}

	vStatus, vReason, vErr := e.VerifyActualSessionModel(
		string(targetHarness),
		targetModel,
		actualModel,
		hasMeta,
		forkPurpose,
		oneShotGrant,
		childNode.SegmentID,
		task.ID,
		forkReq.Constraints,
	)
	if vErr != nil {
		e.rollbackFailedFork(childNode, childBr.Ref, prevBr, prevBrExisted, prevTask, true, "combination_changed")
		return recordWaiting("combination_changed", firstNonEmptyString(vReason, vErr.Error()))
	}

	if expFP := strings.TrimSpace(req.ExpectedLoginFingerprint); expFP != "" && loginFP != "" && expFP != loginFP {
		reason := fmt.Sprintf("login environment fingerprint changed for harness %q (expected %q, observed %q)", targetHarness, expFP, loginFP)
		e.rollbackFailedFork(childNode, childBr.Ref, prevBr, prevBrExisted, prevTask, true, "combination_changed")
		return recordWaiting("combination_changed", reason)
	}

	effectiveActualModel := firstNonEmptyString(actualModel, targetModel)
	effectiveActualEffort := firstNonEmptyString(actualEffort, req.Effort, cfg.Harness.Effort)
	if savedNode, mErr := e.store.UpdateSegmentModelStateAtomic(childNode.SegmentID, storage.SegmentModelStatePatch{
		SetRequested:            true,
		RequestedHarness:        targetHarness,
		RequestedModel:          targetModel,
		RequestedEffort:         firstNonEmptyString(req.Effort, cfg.Harness.Effort),
		SetActual:               true,
		ActualHarness:           targetHarness,
		ActualModel:             effectiveActualModel,
		ActualEffort:            effectiveActualEffort,
		ModelVerificationStatus: vStatus,
		ModelVerificationReason: vReason,
	}); mErr == nil {
		childNode = savedNode
	}

	// Separately register the authoritative TaskAttempt bound to TaskID, SegmentID, BranchRef, Harness, Model, WorktreePath,
	// reusing childGrant.AttemptID so TaskAttempt.ID, Task.ActiveAttemptID, Grant.AttemptID, and DriverSlot.AttemptID are strictly identical.
	if loginFP == "" {
		if pol, ok := e.GetHarnessPolicy(string(targetHarness)); ok {
			loginFP = strings.TrimSpace(pol.LoginEnvFingerprint)
		}
	}
	updatedTask, att, aErr := e.store.CreateTaskAttemptAtomic(task.ID, model.TaskAttempt{
		ID:                  childGrant.AttemptID,
		SegmentID:           childNode.SegmentID,
		ParentSegmentID:     parentNode.SegmentID,
		BranchRef:           childBr.Ref,
		Harness:             targetHarness,
		Model:               effectiveActualModel,
		WorktreePath:        wsDir,
		WorktreeLeaseID:     p.worktreeLeaseID,
		LoginEnvFingerprint: loginFP,
		Status:              model.AttemptStatusActive,
		MaxRetries:          storage.DefaultTaskMaxRetries,
	}, model.AttemptStatusSuperseded, nil, caller.SourceLabel())
	if aErr != nil {
		e.rollbackFailedFork(childNode, childBr.Ref, prevBr, prevBrExisted, prevTask, true, "attempt_registration_failed")
		if p.onRollback != nil {
			p.onRollback()
		}
		return TaskDelegationResult{}, translateStorageError(aErr)
	}
	e.syncTaskCache(updatedTask)
	e.broadcastTaskChanged(updatedTask)

	if p.afterAttemptCreated != nil {
		if rollbackReason, hookErr := p.afterAttemptCreated(updatedTask, att, childNode); hookErr != nil {
			if rollbackReason == "" {
				rollbackReason = "after_attempt_created_failed"
			}
			e.rollbackFailedFork(childNode, childBr.Ref, prevBr, prevBrExisted, prevTask, true, rollbackReason)
			if p.onRollback != nil {
				p.onRollback()
			}
			return TaskDelegationResult{}, hookErr
		}
	}

	// Persist ForkMethod durably so native_fork does not degrade to prefix_replay after slot close/restart.
	if e.store != nil && forkRes.Method != "" {
		_ = e.store.SetMetaJSON("p301:fork_method:"+childNode.SegmentID, forkRes.Method)
	}

	// If a prior active attempt on this task was superseded by this new delegation, immediately
	// seal its segment (core-checkpoint), close its slot, and revoke its attempt token.
	if p.existingTaskPriorSegID != "" && p.existingTaskPriorSegID != childNode.SegmentID {
		_ = e.sealSegmentCheckpointQuietly(p.existingTaskPriorSegID, "superseded_by_new_delegation_attempt")
	}

	slotInfo, _ = e.InspectDriverSlot(childNode.SegmentID)
	slotInfo.AttemptID = att.ID
	slotInfo.ForkMethod = forkRes.Method
	slotInfo.ActualModel = effectiveActualModel
	slotInfo.ActualEffort = effectiveActualEffort
	slotInfo.LoginEnvFingerprint = loginFP
	slotInfo.VerificationStatus = vStatus
	slotInfo.VerificationReason = vReason

	visibleActions := e.visibleActionsForSegmentScope(childNode.SegmentID, childGrant.AttemptID, childNode.Scope)

	attCopy := att
	segCopy := childNode
	brCopy := childBr
	grantCopy := childGrant
	return TaskDelegationResult{
		Delegated: true,
		Registration: DelegationRegistration{
			TaskID:        updatedTask.ID,
			AttemptID:     att.ID,
			AttemptEpoch:  att.Epoch,
			BranchRef:     childBr.Ref,
			FullBranchRef: childBr.FullRef,
			SegmentID:     childNode.SegmentID,
			DriverSlot:    slotInfo,
		},
		Task:                  updatedTask,
		Attempt:               &attCopy,
		Segment:               &segCopy,
		Branch:                &brCopy,
		Grant:                 &grantCopy,
		AnchorMasterMsgID:     anchorID,
		AnchorMasterText:      anchorText,
		ForkBrief:             forkBrief,
		WakeupPrompt:          forkRes.WakeupPrompt,
		VisibleDorothyActions: visibleActions,
		MarkdownPath:          childNode.MarkdownPath,
		Boundary:              boundary,
	}, nil
}

// CompleteTaskDelegation seals the delegated task segment (writing [handoff:<segment-id>] if not
// already sealed by the segment itself), dynamically merges its handoff into TargetRef (hot_merge
// or rotate_merge per D161/D164), updates the single ManagedTask card & TaskAttempt, and returns
// a structured DelegationMergeReceipt (P3-01 step 2, V3-01).
func (e *Engine) CompleteTaskDelegation(
	ctx context.Context,
	caller model.CallerIdentity,
	req DelegationCompletionRequest,
) (DelegationCompletionResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return DelegationCompletionResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	taskID := strings.TrimSpace(req.TaskID)
	if taskID == "" {
		return DelegationCompletionResult{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "task_id is required"}
	}
	if req.CompleteTask && caller.Kind == model.CallerSegmentAttempt && caller.Scope.Role == model.SegmentRoleTask {
		return DelegationCompletionResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "task_self_accept_forbidden",
			Message: "task fork segments cannot self-accept/complete tasks; submit evidence and sealed handoff to parent",
		}
	}

	task, found, err := e.loadTaskAuthoritative(taskID)
	if err != nil {
		return DelegationCompletionResult{}, translateStorageError(err)
	}
	if !found {
		return DelegationCompletionResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "task not found"}
	}
	if !e.taskAllowedForCaller(caller, task, "") {
		return DelegationCompletionResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("caller %q is not authorized to complete delegation for task %q", caller.SourceLabel(), task.ID),
		}
	}

	// Reject terminal tasks BEFORE touching any segment or attempt state (never seal/merge a cancelled or completed task).
	if task.Status == "completed" || task.Status == "cancelled" {
		return DelegationCompletionResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "task_terminal",
			Message: fmt.Sprintf("task %q is already %s and cannot be completed or merged", task.ID, task.Status),
		}
	}

	attID := strings.TrimSpace(req.AttemptID)
	if attID == "" {
		attID = strings.TrimSpace(task.ActiveAttemptID)
	}
	epoch := req.Epoch
	if epoch == 0 {
		epoch = task.ActiveEpoch
	}

	// Fence stale attempts/epochs before mutating segment or task state.
	if (task.ActiveAttemptID != "" && attID != "" && attID != task.ActiveAttemptID) ||
		(task.ActiveEpoch > 0 && epoch != task.ActiveEpoch) {
		saved, _ := e.store.RecordStaleReceiptAtomic(task.ID, model.StaleReceiptRecord{
			TaskID:         task.ID,
			AttemptID:      attID,
			SegmentID:      task.SegmentID,
			Epoch:          epoch,
			Kind:           "delegation_complete",
			Status:         "completed",
			Summary:        strings.TrimSpace(req.Summary),
			RejectedReason: fmt.Sprintf("fenced_stale_delegation_completion (active_attempt=%s active_epoch=%d)", task.ActiveAttemptID, task.ActiveEpoch),
			ReceivedAt:     e.now().UTC(),
		})
		if saved.ID != "" {
			e.syncTaskCache(saved)
		}
		return DelegationCompletionResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "stale_attempt",
			Message: fmt.Sprintf("stale completion from attempt %q (epoch %d) rejected", attID, epoch),
		}
	}
	if task.NeedsVerification {
		return DelegationCompletionResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "task_needs_verification",
			Message: "task requires verification before completion/merge",
		}
	}

	// Require an authoritative, non-terminal delegated TaskAttempt so waiting/blocked tasks
	// (whose task.SegmentID still points to parent/main) NEVER seal or merge main!
	if attID == "" {
		return DelegationCompletionResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "no_active_attempt",
			Message: fmt.Sprintf("task %q has no active delegated attempt (status=%s)", task.ID, task.Status),
		}
	}
	att, hasAtt, err := e.store.GetTaskAttempt(attID)
	if err != nil {
		return DelegationCompletionResult{}, translateStorageError(err)
	}
	if !hasAtt {
		return DelegationCompletionResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "no_active_attempt",
			Message: fmt.Sprintf("delegated attempt %q not found for task %q", attID, task.ID),
		}
	}
	if att.TaskID != task.ID || att.Status.IsTerminal() {
		return DelegationCompletionResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "stale_attempt",
			Message: fmt.Sprintf("attempt %q is terminal (%s) or does not belong to task %q", att.ID, att.Status, task.ID),
		}
	}

	// Resolve delegated child segment strictly from the attempt (or its rotated task successor if
	// different from ParentSegmentID), never falling back to main or the parent segment.
	segID := strings.TrimSpace(att.SegmentID)
	if strings.TrimSpace(task.SegmentID) != "" && task.SegmentID != segID && task.SegmentID != att.ParentSegmentID {
		if candNode, okCand, cErr := e.store.GetSegmentNode(task.SegmentID); cErr == nil && okCand && candNode.Role == model.SegmentRoleTask {
			segID = candNode.SegmentID
		}
	}
	if segID == "" {
		return DelegationCompletionResult{}, &ActionExecError{Status: http.StatusConflict, Code: "segment_missing", Message: "delegated attempt has no bound segment"}
	}

	allArtifacts := slices.Clone(task.ReusedArtifacts)
	for _, a := range req.Artifacts {
		if trimmed := strings.TrimSpace(a); trimmed != "" && !slices.Contains(allArtifacts, trimmed) {
			allArtifacts = append(allArtifacts, trimmed)
		}
	}

	segNode, _, err := e.store.ResolveSegmentOrRef(segID)
	if err != nil {
		return DelegationCompletionResult{}, translateStorageError(err)
	}
	if segNode.Role == model.SegmentRoleMain || segNode.Ref == "main" ||
		(att.ParentSegmentID != "" && segNode.SegmentID == att.ParentSegmentID) {
		return DelegationCompletionResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "invalid_delegated_segment",
			Message: fmt.Sprintf("segment %q (role=%s, ref=%s) is not a delegated child task segment", segNode.SegmentID, segNode.Role, segNode.Ref),
		}
	}
	if segNode.Status == model.SegmentStatusCancelled {
		return DelegationCompletionResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "segment_cancelled",
			Message: fmt.Sprintf("delegated segment %q was cancelled and cannot be merged", segNode.SegmentID),
		}
	}

	// Seal segment if not yet sealed, preserving [handoff:<segment-id>] if the delegated
	// segment already sealed itself via doro at the turn boundary.
	sealedNode := segNode
	if segNode.Status != model.SegmentStatusSealed {
		sealSummary := strings.TrimSpace(req.Summary)
		if sealSummary == "" && req.ForceCheckpoint {
			sealSummary = e.BuildEvidenceCheckpointSummary(segNode, "delegation_completed")
		}
		sealed, sErr := e.SealSegmentWithHandoffRequest(ctx, caller, model.SegmentSealRequest{
			SegmentID: segNode.SegmentID,
			Summary:   sealSummary,
			Artifacts: allArtifacts,
		}, "delegation_completed", req.ForceCheckpoint)
		if sErr != nil {
			return DelegationCompletionResult{}, sErr
		}
		sealedNode = sealed
	}
	if sealedNode.Handoff != nil {
		for _, a := range sealedNode.Handoff.Artifacts {
			if trimmed := strings.TrimSpace(a); trimmed != "" && !slices.Contains(allArtifacts, trimmed) {
				allArtifacts = append(allArtifacts, trimmed)
			}
		}
	}

	handoffSummary := strings.TrimSpace(req.Summary)
	handoffSource := "core-checkpoint"
	if sealedNode.Handoff != nil {
		if handoffSummary == "" {
			handoffSummary = strings.TrimSpace(sealedNode.Handoff.Summary)
		}
		if sealedNode.Handoff.Source != "" {
			handoffSource = sealedNode.Handoff.Source
		}
	}
	if handoffSummary == "" {
		handoffSummary = fmt.Sprintf("Delegated task %s segment %s completed.", task.ID, sealedNode.SegmentID)
	}

	targetRef := model.NormalizeBranchRef(req.TargetRef)
	if targetRef == "" {
		targetRef = "main"
	}

	mergeResp, mErr := e.MergeSegmentDynamic(ctx, caller, model.SegmentMergeRequest{
		SourceSegmentID: sealedNode.SegmentID,
		TargetRef:       targetRef,
		Summary:         handoffSummary,
		ForceRotate:     req.ForceRotate,
	})
	if mErr != nil {
		return DelegationCompletionResult{}, mErr
	}

	now := e.now().UTC()
	handoffRef := "handoff:" + sealedNode.SegmentID
	updatedTask, updatedAtt, uErr := e.store.UpdateTaskAndAttemptAtomic(task.ID, att.ID, nil, caller.SourceLabel(), func(t *model.ManagedTask, a *model.TaskAttempt) error {
		if t.Status == "cancelled" {
			return storage.ErrTaskTerminal
		}
		t.HandoffRef = handoffRef
		t.WaitingReason = ""
		t.ReusedArtifacts = allArtifacts
		if strings.TrimSpace(t.Evidence) == "" {
			t.Evidence = handoffSummary
		}
		if req.CompleteTask {
			t.Status = "completed"
			t.CompletionNotified = true
		}
		t.AvailableActions = model.ComputeTaskAvailableActions(*t)
		if a != nil {
			a.Status = model.AttemptStatusCompleted
			a.HandoffRef = handoffRef
			a.HandoffSource = handoffSource
			a.ArtifactRefs = allArtifacts
			a.FinishedAt = now
		}
		return nil
	})
	if uErr != nil {
		return DelegationCompletionResult{}, translateStorageError(uErr)
	}
	if req.CompleteTask {
		e.revokeTaskSegmentCredentials(updatedTask.ID)
	}
	e.syncTaskCache(updatedTask)
	e.broadcastTaskChanged(updatedTask)

	receipt := DelegationMergeReceipt{
		SourceSegmentID:      sealedNode.SegmentID,
		TargetSegmentID:      mergeResp.Target.SegmentID,
		TargetBranchRef:      mergeResp.Branch.Ref,
		Mode:                 mergeResp.Mode,
		RotatedFromSegmentID: mergeResp.RotatedFromSegmentID,
		HandoffRef:           handoffRef,
		HandoffSource:        handoffSource,
		MergeMessageID:       mergeResp.MergeMessage.ID,
		Summary:              handoffSummary,
		Artifacts:            allArtifacts,
		MergedAt:             now,
	}

	var attPtr *model.TaskAttempt
	if updatedAtt != nil {
		cp := *updatedAtt
		attPtr = &cp
	} else if hasAtt {
		cp := att
		attPtr = &cp
	}

	return DelegationCompletionResult{
		Task:          updatedTask,
		Attempt:       attPtr,
		SealedSegment: mergeResp.Source,
		Merge:         mergeResp,
		Receipt:       receipt,
		Boundary:      e.BuildVerificationBoundaryNote(),
	}, nil
}

// InspectTaskDelegation returns a full read-only snapshot of a delegated task for client
// detach/reconnect continuity verification (P3-01 step 3): reported harness, actual model,
// workspace dir, visible dorothy actions, per-segment Markdown history, [handoff:<seg>] status,
// and merge receipt.
func (e *Engine) InspectTaskDelegation(
	caller model.CallerIdentity,
	taskID string,
) (DelegationReconnectSnapshot, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return DelegationReconnectSnapshot{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	tid := strings.TrimSpace(taskID)
	if tid == "" {
		return DelegationReconnectSnapshot{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "task_id is required"}
	}

	task, found, err := e.loadTaskAuthoritative(tid)
	if err != nil {
		return DelegationReconnectSnapshot{}, translateStorageError(err)
	}
	if !found {
		return DelegationReconnectSnapshot{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "task not found"}
	}
	if !e.taskAllowedForCaller(caller, task, "") {
		return DelegationReconnectSnapshot{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("caller %q is not authorized to inspect task %q", caller.SourceLabel(), task.ID),
		}
	}

	attempts, err := e.store.ListTaskAttempts(task.ID)
	if err != nil {
		return DelegationReconnectSnapshot{}, translateStorageError(err)
	}

	var activeAtt *model.TaskAttempt
	for i := range attempts {
		if attempts[i].ID == task.ActiveAttemptID {
			cp := attempts[i]
			activeAtt = &cp
			break
		}
	}
	if activeAtt == nil && len(attempts) > 0 {
		cp := attempts[len(attempts)-1]
		activeAtt = &cp
	}

	segID := strings.TrimSpace(task.SegmentID)
	if segID == "" && activeAtt != nil {
		segID = strings.TrimSpace(activeAtt.SegmentID)
	}

	var segNode model.SegmentNode
	var segBr model.BranchRefState
	var msgs []model.HistoryMessage
	var handoff *model.SegmentHandoff
	var hasHandoffBlock bool
	var slotInfo DriverProcessSlotInfo
	var visibleActions []model.ActionName
	var mergeReceipt *DelegationMergeReceipt

	var mainSealedSet map[string]bool
	if caller.Kind == model.CallerSegmentAttempt && caller.Scope.Role == model.SegmentRoleDream {
		if reachable, rErr := e.store.MainReachableSealedSegments(); rErr == nil {
			mainSealedSet = make(map[string]bool, len(reachable))
			for _, s := range reachable {
				mainSealedSet[s.SegmentID] = true
			}
		}
	}

	if segID != "" {
		if n, br, rErr := e.store.ResolveSegmentOrRef(segID); rErr == nil {
			// Enforce segment read scope BEFORE reading Markdown messages, handoff, or merge receipts
			// so restricted views, branches, or superseded attempts can never inspect main or newer attempts.
			if e.callerCanReadSegment(caller, n, mainSealedSet) {
				segNode = n
				segBr = br
				handoff = n.Handoff
				if info, okSlot := e.InspectDriverSlot(n.SegmentID); okSlot {
					slotInfo = info
				}
				if e.segDocs != nil {
					if _, docMsgs, docHandoff, dErr := e.segDocs.ReadSegmentDoc(n.SegmentID); dErr == nil {
						msgs = docMsgs
						if handoff == nil && docHandoff != nil {
							handoff = docHandoff
						}
						if docHandoff != nil {
							hasHandoffBlock = true
						}
					}
					if !hasHandoffBlock && strings.TrimSpace(n.MarkdownPath) != "" {
						if raw, rErr := os.ReadFile(n.MarkdownPath); rErr == nil {
							if strings.Contains(string(raw), fmt.Sprintf("## [handoff:%s]", n.SegmentID)) {
								hasHandoffBlock = true
							}
						}
					}
				}
				attID := ""
				if activeAtt != nil {
					attID = activeAtt.ID
				}
				visibleActions = e.visibleActionsForSegmentScope(n.SegmentID, attID, n.Scope)
				mergeReceipt = e.reconstructMergeReceipt(n, task)
			}
		}
	}

	connected, _ := e.ClientCounts()
	reportedHarness := firstNonEmptyHarness(slotInfo.Harness, segNode.ActualHarness, segNode.Harness, task.Harness)
	reportedModel := firstNonEmptyString(slotInfo.ActualModel, segNode.ActualModel, segNode.Model, task.Model)
	reportedEffort := firstNonEmptyString(slotInfo.ActualEffort, segNode.ActualEffort, segNode.RequestedEffort)
	wsDir := firstNonEmptyString(slotInfo.WorkspaceDir, segNode.WorkspaceDir, task.WorktreePath)

	reg := DelegationRegistration{
		TaskID:        task.ID,
		AttemptID:     task.ActiveAttemptID,
		AttemptEpoch:  task.ActiveEpoch,
		BranchRef:     firstNonEmptyString(segBr.Ref, task.BranchRef),
		FullBranchRef: firstNonEmptyString(segBr.FullRef, model.FullBranchRef(firstNonEmptyString(segBr.Ref, task.BranchRef))),
		SegmentID:     segNode.SegmentID,
		DriverSlot:    slotInfo,
	}
	if activeAtt != nil && reg.AttemptID == "" {
		reg.AttemptID = activeAtt.ID
		reg.AttemptEpoch = activeAtt.Epoch
	}
	if reg.DriverSlot.AttemptID == "" && reg.AttemptID != "" {
		reg.DriverSlot.AttemptID = reg.AttemptID
	}

	task.AvailableActions = model.ComputeTaskAvailableActions(task)
	return DelegationReconnectSnapshot{
		CoreInstanceID:          e.InstanceID(),
		CoreRunning:             true,
		ConnectedClients:        connected,
		Registration:            reg,
		Task:                    task,
		Attempts:                attempts,
		Segment:                 segNode,
		Branch:                  segBr,
		ReportedHarness:         reportedHarness,
		ReportedModel:           reportedModel,
		ReportedEffort:          reportedEffort,
		ModelVerificationStatus: firstNonEmptyString(slotInfo.VerificationStatus, segNode.ModelVerificationStatus),
		WorkspaceID:             firstNonEmptyString(segNode.WorkspaceID, task.Workspace),
		WorkspaceDir:            wsDir,
		VisibleDorothyActions:   visibleActions,
		MarkdownPath:            segNode.MarkdownPath,
		HasHandoffBlock:         hasHandoffBlock,
		Messages:                msgs,
		Handoff:                 handoff,
		MergeReceipt:            mergeReceipt,
		WaitingReason:           firstNonEmptyString(task.WaitingReason, segNode.WaitingReason),
		Boundary:                e.BuildVerificationBoundaryNote(),
	}, nil
}

// --- Internal Helpers ---

func (e *Engine) resolveMasterAnchorMessage(parent model.SegmentNode, requestedAnchorID string) (anchorID, anchorText, forkFromID string) {
	reqID := strings.TrimSpace(requestedAnchorID)
	forkFromID = parent.LastMessageID

	if e.segDocs == nil {
		return firstNonEmptyString(reqID, parent.LastMessageID), "", forkFromID
	}
	_, msgs, _, err := e.segDocs.ReadSegmentDoc(parent.SegmentID)
	if err != nil || len(msgs) == 0 {
		return firstNonEmptyString(reqID, parent.LastMessageID), "", forkFromID
	}

	if reqID != "" {
		for _, m := range msgs {
			if m.ID == reqID {
				return m.ID, m.Text, m.ID
			}
		}
		return reqID, "", forkFromID
	}

	// Default to the latest master message in the parent segment.
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Speaker == model.SpeakerMaster {
			return msgs[i].ID, msgs[i].Text, msgs[i].ID
		}
	}
	last := msgs[len(msgs)-1]
	return last.ID, last.Text, last.ID
}

func (e *Engine) ensureDelegationTask(
	caller model.CallerIdentity,
	req TaskDelegationRequest,
	parentNode model.SegmentNode,
	wsID, wsDir, anchorID string,
	targetHarness model.HarnessKind,
	targetModel string,
) (model.ManagedTask, *ActionExecError) {
	if tid := strings.TrimSpace(req.TaskID); tid != "" {
		existing, found, err := e.loadTaskAuthoritative(tid)
		if err != nil {
			return model.ManagedTask{}, translateStorageError(err)
		}
		if found {
			if !e.taskAllowedForCaller(caller, existing, "") {
				return model.ManagedTask{}, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "workspace_out_of_scope",
					Message: fmt.Sprintf("task %q belongs to workspace %q outside caller scope", existing.ID, existing.Workspace),
				}
			}
			if existing.Status == "completed" || existing.Status == "cancelled" {
				return model.ManagedTask{}, &ActionExecError{
					Status:  http.StatusConflict,
					Code:    "task_terminal",
					Message: fmt.Sprintf("task %q is already %s", existing.ID, existing.Status),
				}
			}
			updated, uErr := e.store.UpdateTaskWithVersion(existing.ID, nil, caller.SourceLabel(), func(t *model.ManagedTask) error {
				if len(req.AcceptanceCriteria) > 0 && len(t.AcceptanceCriteria) == 0 {
					t.AcceptanceCriteria = slices.Clone(req.AcceptanceCriteria)
				}
				if anchorID != "" && t.AnchorMasterMsgID == "" {
					t.AnchorMasterMsgID = anchorID
				}
				if wsID != "" && t.Workspace == "" {
					t.Workspace = wsID
				}
				if wsDir != "" && t.WorktreePath == "" {
					t.WorktreePath = wsDir
				}
				return nil
			})
			if uErr != nil {
				return model.ManagedTask{}, translateStorageError(uErr)
			}
			e.syncTaskCache(updated)
			return updated, nil
		}
	}

	title := strings.TrimSpace(firstNonEmptyString(req.Title, req.Goal))
	if title == "" {
		return model.ManagedTask{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "task title or goal is required"}
	}
	now := e.now().UTC()
	var constraintsCopy *model.ModelInvocationConstraints
	if req.ModelConstraints != nil {
		cp := *req.ModelConstraints
		constraintsCopy = &cp
	}
	taskRec := model.ManagedTask{
		ID:                 strings.TrimSpace(req.TaskID),
		Kind:               model.TaskKindInternalFork,
		Workspace:          wsID,
		BranchRef:          parentNode.Ref,
		SegmentID:          parentNode.SegmentID,
		WorktreePath:       wsDir,
		AnchorMasterMsgID:  anchorID,
		AcceptanceCriteria: slices.Clone(req.AcceptanceCriteria),
		ModelConstraints:   constraintsCopy,
		Harness:            targetHarness,
		Model:              targetModel,
		Title:              title,
		Status:             "in_progress",
		UpdatedBy:          caller.SourceLabel(),
		Version:            1,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	taskRec.AvailableActions = model.ComputeTaskAvailableActions(taskRec)
	created, err := e.store.CreateTask(taskRec)
	if err != nil {
		return model.ManagedTask{}, translateStorageError(err)
	}
	e.syncTaskCache(created)
	e.broadcastTaskChanged(created)
	return created, nil
}

func formatDelegationForkBrief(
	task model.ManagedTask,
	req TaskDelegationRequest,
	wsID, wsDir, anchorID, anchorText string,
) string {
	var b strings.Builder
	goal := strings.TrimSpace(firstNonEmptyString(req.Goal, req.Title, task.Title))
	fmt.Fprintf(&b, "Delegated Task: %s (%s)\n", task.ID, goal)
	if wsID != "" || wsDir != "" {
		fmt.Fprintf(&b, "Workspace: id=%s dir=%s\n", firstNonEmptyString(wsID, "unbound"), wsDir)
	}
	if len(req.Constraints) > 0 {
		b.WriteString("Constraints:\n")
		for _, c := range req.Constraints {
			if trimmed := strings.TrimSpace(c); trimmed != "" {
				fmt.Fprintf(&b, "- %s\n", trimmed)
			}
		}
	}
	criteria := req.AcceptanceCriteria
	if len(criteria) == 0 {
		criteria = task.AcceptanceCriteria
	}
	if len(criteria) > 0 {
		b.WriteString("Acceptance Criteria:\n")
		for _, ac := range criteria {
			if trimmed := strings.TrimSpace(ac); trimmed != "" {
				fmt.Fprintf(&b, "- %s\n", trimmed)
			}
		}
	}
	if anchorID != "" || anchorText != "" {
		fmt.Fprintf(&b, "Master Anchor [%s]: %s\n", anchorID, anchorText)
	}
	return strings.TrimSpace(b.String())
}

func (e *Engine) classifyDelegationLaunchError(harness model.HarnessKind, execErr *ActionExecError) (waitCode string, waitReason string, isWaitable bool) {
	if execErr == nil {
		return "driver_unavailable", "unknown delegation launch error", true
	}
	msg := strings.TrimSpace(execErr.Message)
	lower := strings.ToLower(msg)

	// Policy denials are explicit waiting reasons (NEVER mark harness unreachable!).
	if execErr.Code == "model_policy_blocked" || execErr.Code == "model_autonomous_forbidden" {
		return execErr.Code, msg, true
	}

	// Only driver startup/session errors (502/503 or explicit driver/session codes) should be
	// classified as driver availability waits; 400/403/404/409 auth/scope/conflict errors must
	// NEVER poison harness availability or be swallowed into Waiting: true!
	isDriverLaunchErr := execErr.Code == "driver_unavailable" ||
		execErr.Code == "session_start_failed" ||
		execErr.Status == http.StatusServiceUnavailable ||
		execErr.Status == http.StatusBadGateway
	if !isDriverLaunchErr {
		return "", "", false
	}

	avail, availReason := ClassifyDriverError(errors.New(msg))
	switch {
	case avail == model.AvailabilityUnauthenticated:
		e.RecordHarnessAvailability(string(harness), avail, availReason)
		return "harness_unauthenticated", firstNonEmptyString(availReason, msg), true
	case avail == model.AvailabilityQuotaExhausted:
		e.RecordHarnessAvailability(string(harness), avail, availReason)
		return "quota_exhausted", firstNonEmptyString(availReason, msg), true
	case strings.Contains(lower, "rejected requested model") || strings.Contains(lower, "model_mismatch") || strings.Contains(lower, "model not found"):
		return "combination_changed", msg, true
	case avail == model.AvailabilityNotInstalled || avail == model.AvailabilityUnreachable || execErr.Code == "driver_unavailable":
		e.RecordHarnessAvailability(string(harness), avail, availReason)
		return "driver_unavailable", firstNonEmptyString(availReason, msg), true
	default:
		return "driver_unavailable", msg, true
	}
}

func (e *Engine) visibleActionsForSegmentScope(segmentID, attemptID string, scope model.SegmentScope) []model.ActionName {
	if scope.Role == "" {
		return nil
	}
	all := model.BuiltinActionSpecs()
	visible := make([]model.ActionName, 0, len(scope.AllowedActions))
	for _, spec := range all {
		if slices.Contains(scope.AllowedActions, spec.Name) {
			if spec.Name == model.ActionSegmentFork && !scope.AllowFork {
				continue
			}
			if (spec.Name == model.ActionConfigSet ||
				spec.Name == model.ActionConfigReset ||
				spec.Name == model.ActionConfigRollback ||
				spec.Name == model.ActionHarnessPolicySet ||
				spec.Name == model.ActionModelPolicySet) && !scope.AllowConfigWrite {
				continue
			}
			if spec.Name == model.ActionSegmentTakeover || spec.Name == model.ActionSegmentRelease {
				continue
			}
			if scope.Role == model.SegmentRoleTask && spec.Name == model.ActionTaskComplete {
				continue
			}
			visible = append(visible, spec.Name)
		}
	}
	return visible
}

func (e *Engine) reconstructMergeReceipt(srcNode model.SegmentNode, task model.ManagedTask) *DelegationMergeReceipt {
	mergedInto := strings.TrimSpace(srcNode.MergedInto)
	if mergedInto == "" {
		return nil
	}
	receipt := &DelegationMergeReceipt{
		SourceSegmentID: srcNode.SegmentID,
		TargetSegmentID: mergedInto,
		HandoffRef:      firstNonEmptyString(task.HandoffRef, "handoff:"+srcNode.SegmentID),
		Artifacts:       slices.Clone(task.ReusedArtifacts),
	}
	if srcNode.Handoff != nil {
		receipt.HandoffSource = srcNode.Handoff.Source
		receipt.Summary = srcNode.Handoff.Summary
		if len(srcNode.Handoff.Artifacts) > 0 && len(receipt.Artifacts) == 0 {
			receipt.Artifacts = slices.Clone(srcNode.Handoff.Artifacts)
		}
	}
	var targetNode model.SegmentNode
	var okTarget bool
	mergedViaMessageID := false
	if n, ok, tErr := e.store.GetSegmentNode(mergedInto); tErr == nil && ok {
		targetNode = n
		okTarget = true
	} else {
		// In hot_merge, UpdateSegmentMergedInto stores the merge message ID on srcNode.MergedInto
		// while the target head records srcNode.SegmentID in its MergedSegments slice.
		mergedViaMessageID = true
		receipt.MergeMessageID = mergedInto
		if allSegs, lErr := e.store.ListSegmentNodes(); lErr == nil {
			for _, cand := range allSegs {
				if slices.Contains(cand.MergedSegments, srcNode.SegmentID) {
					targetNode = cand
					okTarget = true
					break
				}
			}
		}
	}
	if okTarget {
		receipt.TargetSegmentID = targetNode.SegmentID
		receipt.TargetBranchRef = targetNode.Ref
		// Check whether targetNode's Markdown doc has a SpeakerMerge record from srcNode.SegmentID
		// so a later hot_merge onto a rotate-created head is NEVER misclassified as rotate_merge.
		var matchedMergeMsg *model.HistoryMessage
		if e.segDocs != nil {
			if _, dstMsgs, _, dErr := e.segDocs.ReadSegmentDoc(targetNode.SegmentID); dErr == nil {
				for i := len(dstMsgs) - 1; i >= 0; i-- {
					if dstMsgs[i].Speaker == model.SpeakerMerge &&
						(dstMsgs[i].MergeFromSegmentID == srcNode.SegmentID || dstMsgs[i].SourceSegmentID == srcNode.SegmentID) {
						cp := dstMsgs[i]
						matchedMergeMsg = &cp
						break
					}
				}
			}
		}
		if !mergedViaMessageID && matchedMergeMsg == nil &&
			targetNode.ForkTrigger == model.ForkTriggerRotate &&
			slices.Contains(targetNode.MergedSegments, srcNode.SegmentID) {
			receipt.Mode = "rotate_merge"
			receipt.RotatedFromSegmentID = targetNode.ParentSegmentID
			receipt.MergedAt = targetNode.CreatedAt
		} else {
			receipt.Mode = "hot_merge"
			if matchedMergeMsg != nil {
				receipt.MergeMessageID = matchedMergeMsg.ID
				receipt.MergedAt = matchedMergeMsg.Timestamp
				if receipt.Summary == "" {
					receipt.Summary = matchedMergeMsg.Text
				}
			}
		}
	}
	return receipt
}

func firstNonNilConstraints(a, b *model.ModelInvocationConstraints) *model.ModelInvocationConstraints {
	if a != nil {
		return a
	}
	return b
}

// isPathWithinWorkspaceRoot validates that candidatePath resolves to rootPath itself or
// a descendant strictly inside rootPath (resolving symlinks on existing ancestors so
// intermediate symlink escapes are caught before os.MkdirAll).
func isPathWithinWorkspaceRoot(rootPath, candidatePath string) (string, bool) {
	canonRoot, err := storage.CanonicalWorkspacePath(rootPath)
	if err != nil {
		return "", false
	}
	absCand, err := filepath.Abs(filepath.Clean(strings.TrimSpace(candidatePath)))
	if err != nil {
		return "", false
	}
	resolvedCand := resolvePathWithExistingAncestorSymlinks(absCand)
	rel, err := filepath.Rel(canonRoot, resolvedCand)
	if err != nil {
		return "", false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return resolvedCand, true
}

func resolvePathWithExistingAncestorSymlinks(absPath string) string {
	cur := filepath.Clean(absPath)
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil && resolved != "" {
			if len(tail) == 0 {
				return filepath.Clean(resolved)
			}
			slices.Reverse(tail)
			parts := append([]string{filepath.Clean(resolved)}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(absPath)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func (e *Engine) syncAuthAttemptSeqFromStore() {
	if e.auth == nil || e.store == nil {
		return
	}
	attempts, err := e.store.ListTaskAttempts("")
	if err != nil {
		return
	}
	var maxSeq uint64
	for _, a := range attempts {
		if strings.HasPrefix(a.ID, "att-") {
			if n, pErr := strconv.ParseUint(strings.TrimPrefix(a.ID, "att-"), 10, 64); pErr == nil && n > maxSeq {
				maxSeq = n
			}
		}
	}
	for {
		cur := e.auth.nextAttempt.Load()
		if cur >= maxSeq {
			break
		}
		if e.auth.nextAttempt.CompareAndSwap(cur, maxSeq) {
			break
		}
	}
}

var (
	p301TaskLocksMu sync.Mutex
	p301TaskLocks   = make(map[string]*sync.Mutex)
)

func lockP301TaskDelegation(dataDir, taskID string) func() {
	key := filepath.Clean(strings.TrimSpace(dataDir)) + "|" + strings.TrimSpace(taskID)
	p301TaskLocksMu.Lock()
	mu, ok := p301TaskLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		p301TaskLocks[key] = mu
	}
	p301TaskLocksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}
