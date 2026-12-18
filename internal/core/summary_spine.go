package core

import (
	"fmt"
	"strings"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/persona"
)

const (
	// DefaultReservedOutputTokens is reserved when checking hard context window limits
	// before sending a new prompt turn (D160, V2-63).
	DefaultReservedOutputTokens = 4096
)

// RotationEvalInput bundles all deterministic inputs for pre-delivery rotation evaluation.
type RotationEvalInput struct {
	Seg                  model.SegmentState
	Cfg                  model.AppConfig
	Now                  time.Time
	IncomingTokens       int
	ContextWindow        int // known model context window (0 if unknown)
	ReservedOutputTokens int
	CacheState           string // "warm", "cold", or "unknown" (informational only; never triggers rotation alone)
}

// RotationDecision reports whether a segment should rotate before the next turn and why.
type RotationDecision struct {
	ShouldRotate bool
	Reason       string
	SoftLimit    int
	HardLimit    int
}

// EvaluateSegmentRotation implements P2-09 / D160 / V2-62 / V2-63 rotation rules:
//   - Calendar midnight crossing (day_rollover) NEVER triggers rotation.
//   - Cache state (warm / cold / unknown) NEVER triggers rotation by itself.
//   - Idle rotation requires BOTH elapsed >= IdleMinutes AND EstimatedTokens >= IdleMinTokens.
//   - Hard context budget is validated BEFORE sending oversized incoming prompts.
//   - Soft token watermark uses min(65% of known context window, cfg.Rotation.MaxTokens).
func EvaluateSegmentRotation(in RotationEvalInput) RotationDecision {
	seg := in.Seg
	cfg := in.Cfg
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}

	softLimit := cfg.Rotation.MaxTokens
	if softLimit <= 0 {
		softLimit = 120000
	}
	hardLimit := softLimit
	if in.ContextWindow > 0 {
		hardLimit = in.ContextWindow
		pct65 := int(float64(in.ContextWindow) * 0.65)
		if pct65 > 0 && pct65 < softLimit {
			softLimit = pct65
		}
	}
	res := RotationDecision{
		SoftLimit: softLimit,
		HardLimit: hardLimit,
	}

	if strings.TrimSpace(seg.SegmentID) == "" {
		res.ShouldRotate = true
		res.Reason = "initial_session"
		return res
	}
	if seg.NeedsRotation {
		reason := strings.TrimSpace(seg.RotationReason)
		if reason == "" {
			reason = "needs_rotation"
		}
		res.ShouldRotate = true
		res.Reason = reason
		return res
	}
	if strings.TrimSpace(seg.ACPSessionID) == "" {
		reason := strings.TrimSpace(seg.RotationReason)
		if reason == "" {
			reason = "initial_session"
		}
		res.ShouldRotate = true
		res.Reason = reason
		return res
	}
	if seg.Harness != "" && seg.Harness != cfg.Harness.Kind {
		res.ShouldRotate = true
		res.Reason = "harness_switched"
		return res
	}
	if cfg.Harness.Model != "" && seg.Model != "" && seg.Model != cfg.Harness.Model {
		res.ShouldRotate = true
		res.Reason = "model_switched"
		return res
	}

	// Hard context budget pre-send check (V2-63): verify incoming payload + output reserve
	// fits within the hard window limit before dispatching.
	reserved := in.ReservedOutputTokens
	if reserved <= 0 && in.IncomingTokens > 0 {
		reserved = DefaultReservedOutputTokens
	}
	if in.IncomingTokens > 0 && hardLimit > 0 && seg.EstimatedTokens+in.IncomingTokens+reserved > hardLimit {
		res.ShouldRotate = true
		res.Reason = "hard_budget_exceeded"
		return res
	}

	// Soft token watermark (D160, V2-63).
	if softLimit > 0 && seg.EstimatedTokens >= softLimit {
		res.ShouldRotate = true
		res.Reason = "token_watermark"
		return res
	}

	// Turn count limit (V2-63).
	if cfg.Rotation.MaxTurns > 0 && seg.TurnCount >= cfg.Rotation.MaxTurns {
		res.ShouldRotate = true
		res.Reason = "turn_limit"
		return res
	}

	// Idle expiration requires BOTH idle duration AND minimum token threshold (V2-63).
	// Calendar day rollover and cache state (warm/cold/unknown) intentionally do NOT rotate (V2-62).
	if !seg.LastReplyAt.IsZero() && cfg.Rotation.IdleMinutes > 0 {
		if now.Sub(seg.LastReplyAt) >= time.Duration(cfg.Rotation.IdleMinutes)*time.Minute &&
			seg.EstimatedTokens >= cfg.Rotation.IdleMinTokens {
			res.ShouldRotate = true
			res.Reason = "idle_expired"
			return res
		}
	}

	return res
}

// SummarySpineView holds the zero-inference D165 Summary Spine sliding window and
// accompanying live context assembled strictly from bbolt + sealed segment files.
type SummarySpineView struct {
	Entries            []persona.SummarySpineEntry
	OmittedSegmentIDs  []string
	RevokedAgreements  []model.Agreement
	BackgroundInFlight []string
}

// BuildSummarySpineForSegment assembles the D165 zero-inference Summary Spine sliding
// window (recent K sealed handoffs within token budget in causal order), revoked agreement
// list for wakeup-time filtering (without mutating sealed .md files), and read-only notices
// for any active background-in-flight segments on the same branch (D163, D165, V2-10, V2-66).
// Makes ZERO model/ACP calls.
func (e *Engine) BuildSummarySpineForSegment(
	startSegID string,
	branchRef string,
	maxSegments int,
	maxTokens int,
) (SummarySpineView, error) {
	var out SummarySpineView
	if e.store == nil {
		return out, nil
	}

	startID := strings.TrimSpace(startSegID)
	normRef := model.NormalizeBranchRef(branchRef)
	if startID == "" && normRef != "" {
		if br, ok, err := e.store.GetBranch(normRef); err == nil && ok {
			startID = br.HeadSegmentID
		}
	}

	if startID != "" {
		sealedNodes, err := e.store.CollectCausalSealedHandoffs(startID)
		if err != nil {
			return out, err
		}
		allEntries := make([]persona.SummarySpineEntry, 0, len(sealedNodes))
		for _, n := range sealedNodes {
			if n.Handoff == nil || strings.TrimSpace(n.Handoff.Summary) == "" {
				continue
			}
			allEntries = append(allEntries, persona.SummarySpineEntry{
				SegmentID:        n.SegmentID,
				Ref:              n.Ref,
				Role:             n.Role,
				Source:           n.Handoff.Source,
				Summary:          n.Handoff.Summary,
				SealedAt:         n.SealedAt,
				MergedFrom:       n.MergedSegments,
				AgreementVersion: n.Handoff.AgreementVersion,
			})
		}
		out.Entries, out.OmittedSegmentIDs = persona.SelectSummarySpineEntries(allEntries, maxSegments, maxTokens)
	}

	// Load inactive/revoked agreements for wakeup-time filtering (V2-10, V2-66).
	if allAg, err := e.store.ListAgreements(true); err == nil {
		for _, ag := range allAg {
			if !ag.Active {
				out.RevokedAgreements = append(out.RevokedAgreements, ag)
			}
		}
	}

	// Collect read-only notices for any active background-in-flight segments on branchRef (D163).
	if normRef != "" {
		if br, ok, err := e.store.GetBranch(normRef); err == nil && ok {
			for _, bgID := range br.BackgroundSegments {
				bgNode, okBg, bErr := e.store.GetSegmentNode(bgID)
				if bErr != nil || !okBg || bgNode.IsTerminal() {
					continue
				}
				notice := fmt.Sprintf(
					"后台施工段 %s（status=%s，write_lease_held=%v，workspace=%s）仍在后台收尾，请勿重复前序施工。",
					bgNode.SegmentID, bgNode.Status, bgNode.WriteLeaseHeld, firstNonEmptyString(bgNode.WorkspaceDir, bgNode.WorkspaceID, "default"),
				)
				out.BackgroundInFlight = append(out.BackgroundInFlight, notice)
			}
		}
	}

	return out, nil
}
