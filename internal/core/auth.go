package core

import (
	"crypto/subtle"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"dorothy/internal/model"
)

type AuthError struct {
	Status  int
	Code    string
	Message string
}

func (e *AuthError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

type SegmentAttemptGrant struct {
	Token     string
	SegmentID string
	AttemptID string
	Scope     model.SegmentScope
	Revoked   bool
}

type ScopedGrant struct {
	Token          string
	Identity       model.CallerIdentity
	Revoked        bool
}

// AuthRegistry is the single authority mapping bearer tokens and internal principals
// to live CallerIdentity grants and tracking segment sealing / revocation (D133, D134).
type AuthRegistry struct {
	mu          sync.RWMutex
	standalone  bool
	ownerToken  string
	ipcToken    string
	nextAttempt atomic.Uint64
	nextGrant   atomic.Uint64

	segmentTokens map[string]*SegmentAttemptGrant
	sealedSegs    map[string]bool
	scopedTokens  map[string]*ScopedGrant
}

func newAuthRegistry(standalone bool, ownerToken string) *AuthRegistry {
	return &AuthRegistry{
		standalone:    standalone,
		ownerToken:    ownerToken,
		segmentTokens: make(map[string]*SegmentAttemptGrant),
		sealedSegs:    make(map[string]bool),
		scopedTokens:  make(map[string]*ScopedGrant),
	}
}

func (a *AuthRegistry) setIPCToken(token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ipcToken = token
}

// IssueSegmentAttempt mints a short-lived capability bound to (segmentID, attemptID, scope)
// and revokes any prior active attempt credentials on the same segment unless allowConcurrentAttempts is true.
func (a *AuthRegistry) IssueSegmentAttempt(segmentID, attemptID string, scope model.SegmentScope) (SegmentAttemptGrant, error) {
	segID := strings.TrimSpace(segmentID)
	if segID == "" {
		segID = "seg-main"
	}
	attID := strings.TrimSpace(attemptID)
	if attID == "" {
		n := a.nextAttempt.Add(1)
		attID = fmt.Sprintf("att-%04d", n)
	}
	tok, err := generateHexToken(ipcTokenBytes)
	if err != nil {
		return SegmentAttemptGrant{}, err
	}
	token := "seg_" + tok

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sealedSegs[segID] {
		return SegmentAttemptGrant{}, &AuthError{
			Status:  http.StatusForbidden,
			Code:    "segment_sealed",
			Message: fmt.Sprintf("segment %q is already sealed", segID),
		}
	}
	for _, existing := range a.segmentTokens {
		if existing.SegmentID == segID {
			existing.Revoked = true
		}
	}
	grant := &SegmentAttemptGrant{
		Token:     token,
		SegmentID: segID,
		AttemptID: attID,
		Scope:     scope,
	}
	a.segmentTokens[token] = grant
	return *grant, nil
}

// SealSegment permanently marks segmentID sealed so every attempt token bound to it
// immediately loses execution authority (D159, D160, V2-70).
func (a *AuthRegistry) SealSegment(segmentID string) {
	segID := strings.TrimSpace(segmentID)
	if segID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sealedSegs[segID] = true
	for _, g := range a.segmentTokens {
		if g.SegmentID == segID {
			g.Revoked = true
		}
	}
}

func (a *AuthRegistry) SealAll() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, g := range a.segmentTokens {
		a.sealedSegs[g.SegmentID] = true
		g.Revoked = true
	}
	for _, g := range a.scopedTokens {
		g.Revoked = true
	}
}

func (a *AuthRegistry) RevokeAttempt(segmentID, attemptID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, g := range a.segmentTokens {
		if g.SegmentID == segmentID && (attemptID == "" || g.AttemptID == attemptID) {
			g.Revoked = true
		}
	}
}

func (a *AuthRegistry) IssueViewGrant(viewID, workspace string, allowedActions []model.ActionName, allowedObjects []string) (ScopedGrant, error) {
	tok, err := generateHexToken(ipcTokenBytes)
	if err != nil {
		return ScopedGrant{}, err
	}
	token := "view_" + tok
	grant := &ScopedGrant{
		Token: token,
		Identity: model.CallerIdentity{
			Kind:           model.CallerAppView,
			ID:             strings.TrimSpace(viewID),
			GrantID:        fmt.Sprintf("grant-%04d", a.nextGrant.Add(1)),
			Workspace:      strings.TrimSpace(workspace),
			AllowedActions: slices.Clone(allowedActions),
			AllowedObjects: slices.Clone(allowedObjects),
		},
	}
	a.mu.Lock()
	a.scopedTokens[token] = grant
	a.mu.Unlock()
	return *grant, nil
}

func (a *AuthRegistry) IssueReflexGrant(ruleID, workspace string, allowedActions []model.ActionName, allowedObjects []string) (ScopedGrant, error) {
	tok, err := generateHexToken(ipcTokenBytes)
	if err != nil {
		return ScopedGrant{}, err
	}
	token := "reflex_" + tok
	grant := &ScopedGrant{
		Token: token,
		Identity: model.CallerIdentity{
			Kind:           model.CallerReflexRule,
			ID:             strings.TrimSpace(ruleID),
			GrantID:        fmt.Sprintf("grant-%04d", a.nextGrant.Add(1)),
			Workspace:      strings.TrimSpace(workspace),
			AllowedActions: slices.Clone(allowedActions),
			AllowedObjects: slices.Clone(allowedObjects),
		},
	}
	a.mu.Lock()
	a.scopedTokens[token] = grant
	a.mu.Unlock()
	return *grant, nil
}

func (a *AuthRegistry) RevokeScopedToken(token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if g, ok := a.scopedTokens[token]; ok {
		g.Revoked = true
	}
}

func (a *AuthRegistry) AuthenticateBearer(header string) (model.CallerIdentity, *AuthError) {
	if !strings.HasPrefix(header, "Bearer ") {
		return model.CallerIdentity{}, &AuthError{
			Status:  http.StatusUnauthorized,
			Code:    "unauthorized",
			Message: "missing or invalid bearer token",
		}
	}
	raw := strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
	if raw == "" {
		return model.CallerIdentity{}, &AuthError{
			Status:  http.StatusUnauthorized,
			Code:    "unauthorized",
			Message: "missing or invalid bearer token",
		}
	}

	a.mu.RLock()
	defer a.mu.RUnlock()

	if a.ownerToken != "" && constantTimeEqual(raw, a.ownerToken) {
		return model.CallerIdentity{
			Kind: model.CallerOwnerClient,
			ID:   "owner_cli",
		}, nil
	}
	if a.ipcToken != "" && constantTimeEqual(raw, a.ipcToken) {
		return model.CallerIdentity{
			Kind: model.CallerLocalCLI,
			ID:   "cli",
		}, nil
	}
	for tok, g := range a.segmentTokens {
		if constantTimeEqual(raw, tok) {
			if a.sealedSegs[g.SegmentID] {
				return model.CallerIdentity{}, &AuthError{
					Status:  http.StatusForbidden,
					Code:    "segment_sealed",
					Message: fmt.Sprintf("segment %q is sealed; credential rejected", g.SegmentID),
				}
			}
			if g.Revoked {
				return model.CallerIdentity{}, &AuthError{
					Status:  http.StatusForbidden,
					Code:    "attempt_revoked",
					Message: fmt.Sprintf("attempt %q on segment %q is no longer active", g.AttemptID, g.SegmentID),
				}
			}
			return model.CallerIdentity{
				Kind:      model.CallerSegmentAttempt,
				ID:        g.SegmentID + "/" + g.AttemptID,
				SegmentID: g.SegmentID,
				AttemptID: g.AttemptID,
				Scope:     g.Scope,
				Workspace: g.Scope.Workspace,
			}, nil
		}
	}
	for tok, g := range a.scopedTokens {
		if constantTimeEqual(raw, tok) {
			if g.Revoked {
				return model.CallerIdentity{}, &AuthError{
					Status:  http.StatusForbidden,
					Code:    "credential_revoked",
					Message: "scoped capability has been revoked",
				}
			}
			return g.Identity, nil
		}
	}

	return model.CallerIdentity{}, &AuthError{
		Status:  http.StatusUnauthorized,
		Code:    "unauthorized",
		Message: "missing or invalid bearer token",
	}
}

// ReverifyCaller checks live validity on every step of a single call, Batch, or PTC execution (D134, V2-72).
func (a *AuthRegistry) ReverifyCaller(caller model.CallerIdentity) *AuthError {
	a.mu.RLock()
	defer a.mu.RUnlock()

	switch caller.Kind {
	case model.CallerOwnerClient, model.CallerLocalCLI:
		return nil
	case model.CallerSegmentAttempt:
		if a.sealedSegs[caller.SegmentID] {
			return &AuthError{
				Status:  http.StatusForbidden,
				Code:    "segment_sealed",
				Message: fmt.Sprintf("segment %q has been sealed", caller.SegmentID),
			}
		}
		for _, g := range a.segmentTokens {
			if g.SegmentID == caller.SegmentID && g.AttemptID == caller.AttemptID {
				if g.Revoked {
					return &AuthError{
						Status:  http.StatusForbidden,
						Code:    "attempt_revoked",
						Message: fmt.Sprintf("attempt %q on segment %q was revoked", caller.AttemptID, caller.SegmentID),
					}
				}
				return nil
			}
		}
		return &AuthError{
			Status:  http.StatusForbidden,
			Code:    "attempt_unknown",
			Message: "segment attempt grant is not registered",
		}
	case model.CallerAppView, model.CallerReflexRule:
		if strings.TrimSpace(caller.GrantID) == "" {
			return &AuthError{
				Status:  http.StatusForbidden,
				Code:    "credential_unknown",
				Message: "scoped capability grant is not registered",
			}
		}
		for _, g := range a.scopedTokens {
			if g.Identity.Kind == caller.Kind && g.Identity.GrantID == caller.GrantID {
				if g.Revoked {
					return &AuthError{
						Status:  http.StatusForbidden,
						Code:    "credential_revoked",
						Message: fmt.Sprintf("%s %q capability was revoked", caller.Kind, caller.ID),
					}
				}
				return nil
			}
		}
		return &AuthError{
			Status:  http.StatusForbidden,
			Code:    "credential_unknown",
			Message: "scoped capability grant is not registered",
		}
	default:
		return &AuthError{
			Status:  http.StatusForbidden,
			Code:    "invalid_caller",
			Message: fmt.Sprintf("unrecognized caller kind %q", caller.Kind),
		}
	}
}

// HasRegisteredViewAction verifies against the authoritative server-side
// ScopedGrant table (never trusting caller-supplied fields) that caller holds
// a live, unrevoked CallerAppView grant with the given ID prefix and action.
func (a *AuthRegistry) HasRegisteredViewAction(caller model.CallerIdentity, idPrefix string, action model.ActionName) bool {
	if caller.Kind != model.CallerAppView || strings.TrimSpace(caller.GrantID) == "" {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	for _, g := range a.scopedTokens {
		if g.Revoked || g.Identity.Kind != model.CallerAppView || g.Identity.GrantID != caller.GrantID {
			continue
		}
		if idPrefix != "" && !strings.HasPrefix(g.Identity.ID, idPrefix) {
			return false
		}
		return slices.Contains(g.Identity.AllowedActions, action)
	}
	return false
}

// VerifyIdentityClaims rejects any attempt by a non-owner caller to spoof owner or parent segment identity (V2-70).
func (a *AuthRegistry) VerifyIdentityClaims(caller model.CallerIdentity, claimedCaller, claimedSegment string) *AuthError {
	if caller.Kind == model.CallerOwnerClient {
		return nil
	}
	if cc := strings.TrimSpace(claimedCaller); cc != "" && cc != string(caller.Kind) && cc != caller.SourceLabel() && cc != caller.ID {
		return &AuthError{
			Status:  http.StatusForbidden,
			Code:    "identity_spoof_rejected",
			Message: fmt.Sprintf("caller %q cannot impersonate %q", caller.SourceLabel(), cc),
		}
	}
	if cs := strings.TrimSpace(claimedSegment); cs != "" && cs != caller.SegmentID {
		return &AuthError{
			Status:  http.StatusForbidden,
			Code:    "identity_spoof_rejected",
			Message: fmt.Sprintf("caller on segment %q cannot act as segment %q", caller.SegmentID, cs),
		}
	}
	return nil
}

func (a *AuthRegistry) AuthorizeAction(
	caller model.CallerIdentity,
	spec model.ActionSpec,
	targetWorkspace string,
	targetID string,
	claimedCaller string,
	claimedSegment string,
) *AuthError {
	if err := a.ReverifyCaller(caller); err != nil {
		return err
	}

	if spoofErr := a.VerifyIdentityClaims(caller, claimedCaller, claimedSegment); spoofErr != nil {
		return spoofErr
	}

	switch caller.Kind {
	case model.CallerOwnerClient:
		return nil

	case model.CallerLocalCLI:
		// In standalone mode, global config/policy writes, master message withdrawals, segment
		// takeover/release, persistent reflex rule/grant mutations, and capability registry
		// mutations require the out-of-band DORO_OWNER_TOKEN.
		if a.standalone {
			switch spec.Name {
			case model.ActionConfigSet, model.ActionConfigReset, model.ActionConfigRollback,
				model.ActionHarnessPolicySet, model.ActionModelPolicySet,
				model.ActionMessageWithdraw,
				model.ActionSegmentTakeover, model.ActionSegmentRelease,
				model.ActionReflexSave, model.ActionReflexEnable, model.ActionReflexUpdate,
				model.ActionReflexPause, model.ActionReflexResume, model.ActionReflexRollback,
				model.ActionReflexRevoke, model.ActionReflexGrantManage,
				model.ActionAppRegister, model.ActionAppRemove, model.ActionAppRevoke:
				return &AuthError{
					Status:  http.StatusForbidden,
					Code:    "owner_capability_required",
					Message: fmt.Sprintf("%s in standalone mode requires DORO_OWNER_TOKEN", spec.Name),
				}
			}
		}
		if spec.Name == model.ActionDreamCandidate {
			return &AuthError{
				Status:  http.StatusForbidden,
				Code:    "forbidden_action",
				Message: "dream.candidate is restricted to dream segments",
			}
		}
		return nil

	case model.CallerSegmentAttempt:
		scope := caller.Scope
		if spec.Name == model.ActionSegmentTakeover || spec.Name == model.ActionSegmentRelease {
			return &AuthError{
				Status:  http.StatusForbidden,
				Code:    "takeover_owner_only",
				Message: fmt.Sprintf("%s is restricted to master clients", spec.Name),
			}
		}
		if spec.Name == model.ActionSegmentFork && !scope.AllowFork {
			return &AuthError{
				Status:  http.StatusForbidden,
				Code:    "fork_forbidden",
				Message: fmt.Sprintf("%s segment %q is not authorized to fork child segments", scope.Role, caller.SegmentID),
			}
		}
		if (spec.Name == model.ActionConfigSet ||
			spec.Name == model.ActionConfigReset ||
			spec.Name == model.ActionConfigRollback ||
			spec.Name == model.ActionHarnessPolicySet ||
			spec.Name == model.ActionModelPolicySet) && !scope.AllowConfigWrite {
			return &AuthError{
				Status:  http.StatusForbidden,
				Code:    "config_write_forbidden",
				Message: "segment does not hold explicit owner authorization to modify global config or harness policy",
			}
		}
		if !slices.Contains(scope.AllowedActions, spec.Name) {
			return &AuthError{
				Status:  http.StatusForbidden,
				Code:    "action_out_of_scope",
				Message: fmt.Sprintf("action %q is not permitted for %s segment %q", spec.Name, scope.Role, caller.SegmentID),
			}
		}
		if ws := strings.TrimSpace(targetWorkspace); ws != "" && scope.IsProjectRestricted() {
			if !scope.AllowsProject(ws) {
				return &AuthError{
					Status:  http.StatusForbidden,
					Code:    "workspace_out_of_scope",
					Message: fmt.Sprintf("workspace %q is outside segment %q allowed projects %v", ws, caller.SegmentID, scope.AllowedProjects),
				}
			}
		}
		if scope.Role == model.SegmentRoleTask && spec.Object == "task" {
			if scope.TaskID == "" || (strings.TrimSpace(targetID) != "" && strings.TrimSpace(targetID) != scope.TaskID) {
				return &AuthError{
					Status:  http.StatusForbidden,
					Code:    "task_out_of_scope",
					Message: fmt.Sprintf("task segment %q is bound only to task %q", caller.SegmentID, scope.TaskID),
				}
			}
			if spec.Name == model.ActionTaskComplete {
				return &AuthError{
					Status:  http.StatusForbidden,
					Code:    "task_self_accept_forbidden",
					Message: "task fork segments may report progress but cannot accept/complete tasks",
				}
			}
		}
		return nil

	case model.CallerAppView, model.CallerReflexRule:
		if !slices.Contains(caller.AllowedActions, spec.Name) {
			return &AuthError{
				Status:  http.StatusForbidden,
				Code:    "action_out_of_scope",
				Message: fmt.Sprintf("action %q is not granted to %s", spec.Name, caller.SourceLabel()),
			}
		}
		if ws := strings.TrimSpace(targetWorkspace); ws != "" && caller.Workspace != "" && ws != caller.Workspace {
			return &AuthError{
				Status:  http.StatusForbidden,
				Code:    "workspace_out_of_scope",
				Message: fmt.Sprintf("workspace %q does not match %s scope %q", ws, caller.SourceLabel(), caller.Workspace),
			}
		}
		if tid := strings.TrimSpace(targetID); tid != "" && len(caller.AllowedObjects) > 0 {
			if !slices.Contains(caller.AllowedObjects, tid) {
				return &AuthError{
					Status:  http.StatusForbidden,
					Code:    "target_out_of_scope",
					Message: fmt.Sprintf("target %q is not in %s allowed objects", tid, caller.SourceLabel()),
				}
			}
		}
		return nil

	default:
		return &AuthError{
			Status:  http.StatusForbidden,
			Code:    "invalid_caller",
			Message: "caller identity is not authorized",
		}
	}
}

func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// InspectSameAccountBoundary checks whether local discovery is readable by the current OS user
// and explicitly states that Dorothy does not claim OS-level process sandboxing (D134, V2-70).
func InspectSameAccountBoundary(ipcPath string) model.SameAccountBoundaryReport {
	report := model.SameAccountBoundaryReport{
		DiscoveryPath:  ipcPath,
		OSLevelSandbox: false,
		BoundaryNote:   "Restricted doro callers refuse ipc.json fallback and strip DORO_HOME/DORO_OWNER_TOKEN, but unmanaged processes running under the same OS user account can still read 0600 local files directly.",
	}
	if strings.TrimSpace(ipcPath) == "" {
		return report
	}
	st, err := os.Stat(ipcPath)
	if err != nil {
		return report
	}
	report.FileMode = fmt.Sprintf("%04o", st.Mode().Perm())
	if f, rErr := os.Open(ipcPath); rErr == nil {
		_ = f.Close()
		report.SameUIDReadable = true
	}
	return report
}
