package ui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"dorothy/internal/persona"
)

// --- Observation primitive 1: ObserveAppList (`dorothy app list`) ---

// ObserveAppList returns approved open panels, active/visible state, and
// available observation modes with strictly zero page body, zero full URLs,
// and zero account/token leakage (webview.md §1).
func (o *WebViewObserver) ObserveAppList(ctx context.Context) (AppListResult, error) {
	if ctx != nil && ctx.Err() != nil {
		return AppListResult{}, o.wrapContextErr(ctx.Err())
	}

	sb := o.sidebar
	sb.mu.Lock()
	activeAppID := sb.activeAppID
	metas := make([]*viewRuntimeMeta, 0, len(sb.openOrder))
	for _, appID := range sb.openOrder {
		if panel, ok := sb.panels[appID]; ok {
			metas = append(metas, o.panelToMetaLocked(panel))
		}
	}
	sb.mu.Unlock()

	o.mu.Lock()
	o.metrics.AppListCalls++
	now := o.nowLocked()
	entries := make([]AppListEntry, 0, len(metas))
	for _, m := range metas {
		modes := []ObservationMode{}
		if !m.binding.Revoked && m.status == ViewStatusReady && m.instance != nil && !m.instance.IsDestroyed() {
			modes = []ObservationMode{ObserveModeRef, ObserveModeFocus, ObserveModeSnapshot, ObserveModeScreenshot}
		}
		hasRef := false
		hint := ""
		if lr, ok := o.localFocus[m.binding.ViewID]; ok && lr != nil &&
			lr.NavEpoch == m.binding.NavEpoch && lr.Origin == m.binding.Origin &&
			lr.Seq > o.cancelledSeq[m.binding.ViewID] && lr.Seq > o.dismissedSeq[m.binding.ViewID] &&
			!lr.Sensitive && !lr.RestrictedSubframe {
			hasRef = true
			if lr.SelectionKind == SelectionRange {
				hint = "有选区"
			} else if lr.SelectionKind == SelectionCaret {
				hint = "有光标"
			} else if lr.ObjectID != "" {
				hint = "已选中对象"
			}
		}
		entries = append(entries, AppListEntry{
			ViewID:           m.binding.ViewID,
			AppID:            m.appID,
			Title:            m.title,
			Trust:            m.trust,
			Origin:           m.binding.Origin, // canonical origin only, never full URL path/query
			Status:           m.status,
			Active:           m.active,
			Visible:          m.visible,
			HasLocalFocusRef: hasRef,
			HasSelectionHint: hint,
			ObservationModes: modes,
			DegradedReason:   m.degradedReason,
		})
	}
	o.mu.Unlock()

	return AppListResult{
		ActiveAppID: activeAppID,
		Apps:        entries,
		ObservedAt:  now,
	}, nil
}

// --- Shared target & binding validation ---

func (o *WebViewObserver) resolveAndValidateTarget(pinned *PinnedObservationTarget, appID, expectedViewID string, expectedEpoch uint64, expectedOrigin string, requireVisible bool) (*viewRuntimeMeta, error) {
	var meta *viewRuntimeMeta

	if pinned != nil {
		// Verify request wasn't released or invalidated by selection cancel/dismiss.
		o.mu.Lock()
		released := o.releasedRequests[pinned.RequestID]
		cancelledAt := o.cancelledSeq[pinned.ViewID]
		dismissedAt := o.dismissedSeq[pinned.ViewID]
		o.mu.Unlock()

		if released {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "pinned observation request was already released", "该请求已结束，请重新发起定位。")
		}
		if pinned.LocalRefSeq > 0 && (pinned.LocalRefSeq <= cancelledAt || pinned.LocalRefSeq <= dismissedAt) {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "selection was cancelled or dismissed after pinning", "原选区已取消或移除，请重新选择目标。")
		}

		m, liveBinding, open := o.snapshotViewByID(pinned.ViewID)
		if !open || m == nil || liveBinding == nil || liveBinding.Revoked || m.binding.Revoked || m.status == ViewStatusClosed {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "pinned view was closed or revoked", "原视图已关闭或权限失效，请重新打开并选择目标。")
		}
		if m.binding.ViewID != pinned.ViewID || m.binding.NavEpoch != pinned.NavEpoch {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "pinned view navigated or reloaded (nav epoch mismatch)", "页面已刷新或导航，原引用已失效，请重新选择。")
		}
		if m.binding.Origin == "" || m.binding.Origin != pinned.Origin {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrAccessDenied, ErrViewOriginMismatch, "pinned view origin changed", "页面来源已变化，已拒绝跨源读取，请重新定位。")
		}
		meta = m
	} else {
		m, err := o.snapshotViewByApp(appID)
		if err != nil {
			return nil, err
		}
		if !m.active || !m.visible {
			o.mu.Lock()
			o.metrics.HiddenViewBlockedCount++
			o.mu.Unlock()
			return nil, newObserveError(ObserveErrViewHidden, ErrObserveViewHidden, fmt.Sprintf("view %q is hidden or in background", m.appID), "后台或隐藏视图不可静默观察，请先切换到该视图。")
		}
		meta = m
	}

	if expectedViewID != "" && expectedViewID != meta.binding.ViewID {
		o.bumpExpired()
		return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "view_id mismatch", "视图实例已变化，请重新定位。")
	}
	if expectedEpoch != 0 && expectedEpoch != meta.binding.NavEpoch {
		o.bumpExpired()
		return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "nav_epoch mismatch", "页面代次已变化，请重新定位。")
	}
	if expectedOrigin != "" {
		normExp, ok := NormalizeOrigin(expectedOrigin)
		if !ok || normExp != meta.binding.Origin {
			return nil, newObserveError(ObserveErrAccessDenied, ErrViewOriginMismatch, "expected origin mismatch", "页面来源不匹配，已拒绝读取。")
		}
	}

	if meta.status == ViewStatusDegraded {
		return nil, newObserveError(ObserveErrUnavailable, ErrWebViewUnavailable, "webview backend unavailable or view degraded", "当前 WebView 不可用，请改用文字说明或手动引用。")
	}
	if meta.binding.Revoked || meta.status == ViewStatusClosed {
		o.bumpExpired()
		return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "view channel revoked", "视图授权已收回，请重新打开并定位。")
	}
	if meta.instance == nil || meta.instance.IsDestroyed() {
		return nil, newObserveError(ObserveErrUnavailable, ErrWebViewUnavailable, "webview backend unavailable or view degraded", "当前 WebView 不可用，请改用文字说明或手动引用。")
	}
	if requireVisible && (!meta.active || !meta.visible) {
		o.mu.Lock()
		o.metrics.HiddenViewBlockedCount++
		o.mu.Unlock()
		return nil, newObserveError(ObserveErrViewHidden, ErrObserveViewHidden, "target view is currently hidden or not foreground", "目标视图当前不可见，无法安全截取或读取后台画面。")
	}

	// Cross-origin defense in depth: verify the mounted instance's current URL
	// still matches the host-issued ViewBinding origin.
	if meta.binding.Origin == "" {
		return nil, newObserveError(ObserveErrAccessDenied, ErrViewOriginMismatch, "view binding has empty origin", "视图来源无效，已拒绝读取。")
	}
	if instURL := strings.TrimSpace(meta.instance.URL()); instURL != "" {
		normInst, ok := NormalizeOrigin(instURL)
		if !ok || normInst != meta.binding.Origin {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrAccessDenied, ErrViewOriginMismatch, fmt.Sprintf("live instance URL %q diverges from bound origin %q", instURL, meta.binding.Origin), "页面已发生跨源跳转，已阻止读取。")
		}
	}

	return meta, nil
}

// revalidateAfterIO prevents TOCTOU leaks if the view closed, navigated,
// refreshed, or had its selection cancelled while Eval or CapturePage was in flight.
func (o *WebViewObserver) revalidateAfterIO(before *viewRuntimeMeta, pinned *PinnedObservationTarget, requireVisible bool) error {
	after, liveBinding, open := o.snapshotViewByID(before.binding.ViewID)
	if !open || after == nil || liveBinding == nil || liveBinding.Revoked || after.binding.Revoked || after.status != ViewStatusReady {
		o.bumpExpired()
		return newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "view closed or revoked during observation", "观察期间视图已关闭或失效，请重新定位。")
	}
	if after.binding.NavEpoch != before.binding.NavEpoch || after.binding.Origin != before.binding.Origin {
		o.bumpExpired()
		return newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "view navigated or reloaded during observation", "观察期间页面已变化，结果已丢弃，请重新选择。")
	}
	if requireVisible && (!after.active || !after.visible) {
		o.mu.Lock()
		o.metrics.HiddenViewBlockedCount++
		o.mu.Unlock()
		return newObserveError(ObserveErrViewHidden, ErrObserveViewHidden, "view became hidden during observation", "观察期间视图切入后台，已丢弃结果。")
	}
	if pinned != nil {
		o.mu.Lock()
		released := o.releasedRequests[pinned.RequestID]
		cancelledAt := o.cancelledSeq[pinned.ViewID]
		dismissedAt := o.dismissedSeq[pinned.ViewID]
		o.mu.Unlock()
		if released || (pinned.LocalRefSeq > 0 && (pinned.LocalRefSeq <= cancelledAt || pinned.LocalRefSeq <= dismissedAt)) {
			o.bumpExpired()
			return newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "selection cancelled or request released during observation", "选区已取消或请求已释放，已丢弃结果。")
		}
	}
	if after.instance == nil || after.instance.IsDestroyed() {
		o.bumpExpired()
		return newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "webview instance destroyed during observation", "视图实例已销毁，请重新打开。")
	}
	if instURL := strings.TrimSpace(after.instance.URL()); instURL != "" {
		normInst, ok := NormalizeOrigin(instURL)
		if !ok || normInst != before.binding.Origin {
			o.bumpExpired()
			return newObserveError(ObserveErrAccessDenied, ErrViewOriginMismatch, "instance origin diverged during observation", "观察期间页面发生跨源跳转，已丢弃结果。")
		}
	}
	return nil
}

func (o *WebViewObserver) bumpExpired() {
	o.mu.Lock()
	o.metrics.ExpiredRefCount++
	o.mu.Unlock()
}

func (o *WebViewObserver) wrapContextErr(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		o.mu.Lock()
		o.metrics.TimeoutCount++
		o.mu.Unlock()
		return newObserveError(ObserveErrTimeout, ErrObserveTimeout, "observation query timed out; stale or new selection will not be substituted", "查询超时，未改用新的选区，请重新定位后重试。")
	}
	return newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, fmt.Sprintf("observation cancelled: %v", err), "观察已取消，请重新发起。")
}

func (o *WebViewObserver) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	o.mu.Lock()
	d := o.timeout
	o.mu.Unlock()
	if d <= 0 {
		d = DefaultObserveTimeout
	}
	return context.WithTimeout(ctx, d)
}

func (o *WebViewObserver) evalWithContext(ctx context.Context, inst WebViewInstance, script string) (any, error) {
	runCtx, cancel := o.withTimeout(ctx)
	defer cancel()

	type evalRes struct {
		val any
		err error
	}
	ch := make(chan evalRes, 1)
	go func() {
		v, err := inst.Eval(script)
		ch <- evalRes{val: v, err: err}
	}()

	select {
	case <-runCtx.Done():
		return nil, o.wrapContextErr(runCtx.Err())
	case res := <-ch:
		return res.val, res.err
	}
}

func (o *WebViewObserver) captureWithContext(ctx context.Context, inst WebViewInstance) ([]byte, error) {
	runCtx, cancel := o.withTimeout(ctx)
	defer cancel()

	type capRes struct {
		data []byte
		err  error
	}
	ch := make(chan capRes, 1)
	go func() {
		b, err := inst.CapturePage()
		ch <- capRes{data: b, err: err}
	}()

	select {
	case <-runCtx.Done():
		return nil, o.wrapContextErr(runCtx.Err())
	case res := <-ch:
		return res.data, res.err
	}
}

// --- Observation primitive 2: ObserveFocus (`dorothy app focus`) ---

// ObserveFocus reads the active or pinned target's role, label, caret/range
// selection, and bounded surrounding text strictly on demand without invoking
// any TS Bridge or dedicated App Context (webview.md §1, V2-23, V2-26, V2-27, V2-28, V2-31).
func (o *WebViewObserver) ObserveFocus(ctx context.Context, req FocusObserveRequest) (*FocusObserveResult, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, o.wrapContextErr(ctx.Err())
	}

	meta, err := o.resolveAndValidateTarget(req.Pinned, req.AppID, req.ExpectedViewID, req.ExpectedNavEpoch, req.ExpectedOrigin, req.RequireVisible)
	if err != nil {
		return nil, err
	}

	o.mu.Lock()
	o.metrics.ContextRequests++
	o.metrics.FocusCalls++
	o.mu.Unlock()

	maxSel := req.MaxSelectionRunes
	if maxSel <= 0 {
		maxSel = DefaultFocusSelectionMaxRunes
	}
	maxCtx := req.MaxContextRunes
	if maxCtx <= 0 {
		maxCtx = DefaultFocusContextRunes
	}

	// Explicit quote path: return the host-captured, provenance-verified quoted
	// excerpt directly so platforms that drop DOM selection on blur still resolve
	// the exact user-quoted snippet without reading unrelated or empty DOM state.
	if req.Pinned != nil && req.Pinned.Explicit {
		quotedText, redacted := ScrubSensitiveTokens(req.Pinned.QuotedText)
		selBounded, selTrunc, selOmitted := boundRunes(quotedText, maxSel)
		if strings.TrimSpace(selBounded) == "" && strings.TrimSpace(req.Pinned.ObjectID) == "" {
			return nil, newObserveError(ObserveErrNoSelection, ErrObserveNoSelection, "explicit quote carries no text or object id", "显式引用内容为空，请重新选择内容。")
		}
		res := &FocusObserveResult{
			ViewID:               meta.binding.ViewID,
			AppID:                meta.appID,
			NavEpoch:             meta.binding.NavEpoch,
			Origin:               meta.binding.Origin,
			Trust:                meta.trust,
			SourceLabel:          meta.title,
			ObjectID:             req.Pinned.ObjectID,
			NodeID:               req.Pinned.NodeID,
			NodeFingerprint:      req.Pinned.NodeFingerprint,
			ControlKind:          ControlPlainText,
			Role:                 "quote",
			SelectionKind:        req.Pinned.SelectionKind,
			RangeLabel:           req.Pinned.RangeLabel,
			SelectedText:         selBounded,
			Truncated:            selTrunc,
			OmittedRunes:         selOmitted,
			RedactedSecrets:      redacted,
			UntrustedExternal:    true,
			NotMasterInstruction: true,
			NotWriteConfirmation: true,
			ObservedAt:           o.nowLockedSafe(),
		}
		return res, nil
	}

	targetNodeID := ""
	if req.Pinned != nil {
		targetNodeID = req.Pinned.NodeID
	}
	script := BuildFocusProbeJS(targetNodeID, req.IncludeContext, maxSel, maxCtx)
	rawVal, err := o.evalWithContext(ctx, meta.instance, script)
	if err != nil {
		if errors.Is(err, ErrObserveTimeout) || errors.Is(err, ErrObserveRefExpired) {
			return nil, err
		}
		if errors.Is(err, ErrViewChannelRevoked) {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "webview channel revoked during focus query", "视图已关闭，请重新定位。")
		}
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, fmt.Sprintf("focus probe failed: %v", err), "无法从该页面读取焦点，请使用「引用选区」或手动粘贴片段。")
	}

	if err := o.revalidateAfterIO(meta, req.Pinned, req.RequireVisible); err != nil {
		return nil, err
	}

	probe, err := decodeFocusProbe(rawVal)
	if err != nil {
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, fmt.Sprintf("invalid focus probe response: %v", err), "该页面不支持通用选区探测，请手动引用或粘贴片段。")
	}

	// Fail-closed: verify reported document origin strictly matches ViewBinding origin (anti-cross-origin/opaque leak).
	if normProbe, ok := NormalizeOrigin(probe.Origin); !ok || normProbe != meta.binding.Origin {
		return nil, newObserveError(ObserveErrAccessDenied, ErrViewOriginMismatch, fmt.Sprintf("probe origin %q != bound origin %q", probe.Origin, meta.binding.Origin), "检测到跨源或无效来源内容，已阻止导出。")
	}

	if probe.Unsupported {
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, "page/platform reported unsupported focus preservation", "平台不支持可靠保留选区，请点击「引用选区」或手动附加。")
	}
	if probe.RestrictedSubframe || probe.ControlKind == ControlRestrictedSubframe {
		o.mu.Lock()
		o.metrics.BlockedSensitiveCount++
		o.mu.Unlock()
		return nil, newObserveError(ObserveErrAccessDenied, ErrObserveAccessDenied, "focused target is inside a restricted or cross-origin subpage", "受限子页面禁止自动读取，请改用文字说明或手动引用非敏感内容。")
	}
	if probe.Sensitive || probe.ControlKind == ControlPassword || IsSensitiveField("", probe.InputType, probe.Autocomplete, probe.FieldName, probe.NodeID, probe.Label, probe.Role, false) {
		o.mu.Lock()
		o.metrics.BlockedSensitiveCount++
		o.mu.Unlock()
		return nil, newObserveError(ObserveErrSensitiveBlocked, ErrObserveSensitiveBlocked, "focused target is a password/token/secret input", "密码、令牌等敏感字段不会送入模型，请改用文字说明。")
	}
	if probe.NodeMissing {
		o.bumpExpired()
		return nil, newObserveError(ObserveErrNodeReplaced, ErrObserveNodeReplaced, "pinned target node no longer exists in DOM", "目标节点已被替换或移除，请重新选择。")
	}

	// If pinned, strictly verify target node identity, fingerprint, revision, and
	// selection range did not drift, vanish, or get replaced (fail-closed, V2-26, V2-28).
	if req.Pinned != nil {
		if req.Pinned.NodeID != "" && probe.NodeID != req.Pinned.NodeID {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrNodeReplaced, ErrObserveNodeReplaced, fmt.Sprintf("target node changed from %q to %q", req.Pinned.NodeID, probe.NodeID), "目标节点已变化，已阻止指向新选区，请重新定位。")
		}
		if req.Pinned.NodeFingerprint != "" && probe.NodeFingerprint != req.Pinned.NodeFingerprint {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrNodeReplaced, ErrObserveNodeReplaced, "target node fingerprint changed or omitted (node replaced or version unknown)", "目标节点已替换或版本不一致，请重新选择。")
		}
		if req.Pinned.DocumentRevision != "" && probe.DocumentRevision != req.Pinned.DocumentRevision {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrNodeReplaced, ErrObserveNodeReplaced, "document revision changed or omitted since selection was pinned", "页面内容版本已变化，请重新确认选区。")
		}
		if req.Pinned.SelectionKind == SelectionRange && probe.SelectionKind == SelectionNone {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "pinned selection was cleared in page", "原选区已被清空，请重新选择。")
		}
		if !req.Pinned.Explicit && (req.Pinned.SelectionKind == SelectionRange || req.Pinned.SelectionKind == SelectionCaret) {
			if probe.SelectionKind != req.Pinned.SelectionKind ||
				probe.StartOffset != req.Pinned.StartOffset ||
				probe.EndOffset != req.Pinned.EndOffset {
				o.bumpExpired()
				return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, fmt.Sprintf("selection range drifted from %s(%d..%d) to %s(%d..%d)", req.Pinned.SelectionKind, req.Pinned.StartOffset, req.Pinned.EndOffset, probe.SelectionKind, probe.StartOffset, probe.EndOffset), "原选区范围已变化，未改用新的选区，请重新定位。")
			}
		}
	}

	if probe.SelectionKind == SelectionNone && strings.TrimSpace(probe.SelectedText) == "" && strings.TrimSpace(probe.ObjectID) == "" {
		return nil, newObserveError(ObserveErrNoSelection, ErrObserveNoSelection, "no active selection or caret found", "页面当前没有有效选区或光标，请先选择内容。")
	}

	// Sanitize, redact inline secrets, and bound selection + context runes.
	selText, redacted1 := ScrubSensitiveTokens(probe.SelectedText)
	selBounded, selTrunc, selOmitted := boundRunes(selText, maxSel)

	beforeText, afterText := "", ""
	redacted2, redacted3 := false, false
	ctxTrunc := false
	ctxOmitted := 0
	if req.IncludeContext {
		beforeText, redacted2 = ScrubSensitiveTokens(probe.BeforeContext)
		afterText, redacted3 = ScrubSensitiveTokens(probe.AfterContext)
		var bt, at bool
		var bo, ao int
		beforeText, bt, bo = boundTailRunes(beforeText, maxCtx)
		afterText, at, ao = boundRunes(afterText, maxCtx)
		ctxTrunc = bt || at
		ctxOmitted = bo + ao
	}

	res := &FocusObserveResult{
		ViewID:               meta.binding.ViewID,
		AppID:                meta.appID,
		NavEpoch:             meta.binding.NavEpoch,
		Origin:               meta.binding.Origin,
		Trust:                meta.trust,
		SourceLabel:          meta.title,
		ObjectID:             strings.TrimSpace(probe.ObjectID),
		NodeID:               strings.TrimSpace(probe.NodeID),
		NodeFingerprint:      strings.TrimSpace(probe.NodeFingerprint),
		ControlKind:          probe.ControlKind,
		Role:                 strings.TrimSpace(probe.Role),
		Label:                truncateRunes(strings.TrimSpace(probe.Label), 120),
		SelectionKind:        probe.SelectionKind,
		StartOffset:          probe.StartOffset,
		EndOffset:            probe.EndOffset,
		RangeLabel:           strings.TrimSpace(probe.RangeLabel),
		SelectedText:         selBounded,
		BeforeContext:        beforeText,
		AfterContext:         afterText,
		Truncated:            selTrunc || ctxTrunc,
		OmittedRunes:         selOmitted + ctxOmitted,
		RedactedSecrets:      redacted1 || redacted2 || redacted3,
		UntrustedExternal:    meta.trust == AppTrustExternal,
		NotMasterInstruction: true,
		NotWriteConfirmation: true,
		ObservedAt:           o.nowLockedSafe(),
	}
	if res.ObjectID == "" && req.Pinned != nil {
		res.ObjectID = req.Pinned.ObjectID
	}
	if res.Role == "" {
		res.Role = string(res.ControlKind)
	}
	return res, nil
}

// --- Observation primitive 3: ObserveSnapshot (`dorothy app snapshot`) ---

// ObserveSnapshot extracts a bounded, visible structured DOM/accessibility tree
// summary around the target or viewport, redacting sensitive/restricted nodes,
// omitting scripts/styles/hidden elements, reporting virtual list clipping, and
// flagging duplicate action labels while forbidding coordinate writes (V2-29, V2-31).
func (o *WebViewObserver) ObserveSnapshot(ctx context.Context, req SnapshotObserveRequest) (*SnapshotObserveResult, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, o.wrapContextErr(ctx.Err())
	}

	meta, err := o.resolveAndValidateTarget(req.Pinned, req.AppID, req.ExpectedViewID, req.ExpectedNavEpoch, req.ExpectedOrigin, req.RequireVisible)
	if err != nil {
		return nil, err
	}

	o.mu.Lock()
	o.metrics.ContextRequests++
	o.metrics.SnapshotCalls++
	o.mu.Unlock()

	limits := req.Limits.withDefaults()
	scope := req.Scope
	if scope == "" {
		scope = SnapshotScopeAroundTarget
	}
	targetNodeID := strings.TrimSpace(req.TargetNodeID)
	if targetNodeID == "" && req.Pinned != nil {
		targetNodeID = req.Pinned.NodeID
	}

	script := BuildSnapshotProbeJS(scope, targetNodeID, limits)
	rawVal, err := o.evalWithContext(ctx, meta.instance, script)
	if err != nil {
		if errors.Is(err, ErrObserveTimeout) || errors.Is(err, ErrObserveRefExpired) {
			return nil, err
		}
		if errors.Is(err, ErrViewChannelRevoked) {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "webview channel revoked during snapshot", "视图已关闭，请重新定位。")
		}
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, fmt.Sprintf("snapshot probe failed: %v", err), "无法提取该页面结构，请改用文字描述或显式引用。")
	}

	if err := o.revalidateAfterIO(meta, req.Pinned, req.RequireVisible); err != nil {
		return nil, err
	}

	probe, err := decodeSnapshotProbe(rawVal)
	if err != nil {
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, fmt.Sprintf("invalid snapshot probe response: %v", err), "页面结构输出无法解析，请改用文字说明。")
	}

	if normProbe, ok := NormalizeOrigin(probe.Origin); !ok || normProbe != meta.binding.Origin {
		return nil, newObserveError(ObserveErrAccessDenied, ErrViewOriginMismatch, fmt.Sprintf("snapshot origin %q != bound origin %q", probe.Origin, meta.binding.Origin), "检测到跨源或无效来源结构数据，已阻止导出。")
	}
	if req.Pinned != nil && targetNodeID != "" && scope == SnapshotScopeAroundTarget && !probe.TargetFound {
		o.bumpExpired()
		return nil, newObserveError(ObserveErrNodeReplaced, ErrObserveNodeReplaced, fmt.Sprintf("pinned target node %q no longer exists for around-target snapshot", targetNodeID), "目标节点已被替换或移除，请重新定位。")
	}

	res := &SnapshotObserveResult{
		ViewID:                   meta.binding.ViewID,
		AppID:                    meta.appID,
		NavEpoch:                 meta.binding.NavEpoch,
		Origin:                   meta.binding.Origin,
		Trust:                    meta.trust,
		Scope:                    scope,
		CoordinateWriteForbidden: true,
		UntrustedExternal:        meta.trust == AppTrustExternal,
		NotMasterInstruction:     true,
		NotWriteConfirmation:     true,
		ObservedAt:               o.nowLockedSafe(),
	}

	state := &snapshotBuildState{
		limits:       limits,
		labelCounts:  make(map[string]int),
		virtualLists: nil,
	}

	res.Nodes = sanitizeSnapshotNodes(probe.Nodes, 1, "", "", "", "", state)
	// Second pass: mark duplicate/ambiguous interactive action labels (V2-29).
	ambiguous := make(map[string]int)
	for lbl, cnt := range state.labelCounts {
		if cnt > 1 {
			ambiguous[lbl] = cnt
		}
	}
	if len(ambiguous) > 0 {
		markAmbiguousSnapshotNodes(res.Nodes, ambiguous)
		res.AmbiguousLabels = ambiguous
	}

	res.Clip = SnapshotClipInfo{
		NodeCount:       state.nodeCount,
		MaxDepthReached: state.maxDepthReached,
		Truncated:       state.depthClipped || state.nodeClipped || state.byteClipped || len(state.virtualLists) > 0,
		DepthClipped:    state.depthClipped,
		NodeClipped:     state.nodeClipped,
		ByteClipped:     state.byteClipped,
		OmittedNodes:    state.omittedNodes,
		TotalBytes:      state.totalBytes,
		VirtualLists:    state.virtualLists,
	}
	res.RedactedSensitiveCount = state.redactedSensitive
	res.RestrictedSubframeCount = state.restrictedSubframes
	return res, nil
}

type snapshotBuildState struct {
	limits              SnapshotLimits
	nodeCount           int
	maxDepthReached     int
	totalBytes          int
	omittedNodes        int
	depthClipped        bool
	nodeClipped         bool
	byteClipped         bool
	redactedSensitive   int
	restrictedSubframes int
	labelCounts         map[string]int
	virtualLists        []VirtualListClip
}

func isOmittedDOMTag(tag string) bool {
	switch strings.ToLower(strings.TrimSpace(tag)) {
	case "script", "style", "noscript", "template", "meta", "link", "head":
		return true
	default:
		return false
	}
}

func isInteractiveRole(role, tag string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "button", "link", "menuitem", "tab", "checkbox", "radio", "switch", "option":
		return true
	}
	switch strings.ToLower(strings.TrimSpace(tag)) {
	case "button", "a", "select":
		return true
	}
	return false
}

func sanitizeSnapshotNodes(raws []RawSnapshotNode, depth int, parentPath, colLabel, cardID, cardTitle string, st *snapshotBuildState) []SnapshotNode {
	if len(raws) == 0 {
		return nil
	}
	if depth > st.limits.MaxDepth {
		st.depthClipped = true
		st.omittedNodes += len(raws)
		return nil
	}

	out := make([]SnapshotNode, 0, len(raws))
	for _, raw := range raws {
		if raw.Hidden || isOmittedDOMTag(raw.Tag) {
			continue
		}
		if st.nodeCount >= st.limits.MaxNodes {
			st.nodeClipped = true
			st.omittedNodes++
			continue
		}

		// Restricted / cross-origin iframe: emit safe placeholder with zero inner DOM (V2-31).
		if raw.RestrictedSubframe {
			st.restrictedSubframes++
			placeholder := SnapshotNode{
				NodeID:           raw.NodeID,
				Role:             "iframe",
				Tag:              "iframe",
				Label:            "[受限/跨源子页面已省略]",
				Restricted:       true,
				WritableByCoords: false,
			}
			estBytes := 64
			if st.totalBytes+estBytes > st.limits.MaxTotalBytes {
				st.byteClipped = true
				st.omittedNodes++
				break
			}
			st.totalBytes += estBytes
			st.nodeCount++
			if depth > st.maxDepthReached {
				st.maxDepthReached = depth
			}
			out = append(out, placeholder)
			continue
		}

		sensitive := raw.Sensitive || IsSensitiveField(raw.Tag, raw.InputType, raw.Autocomplete, raw.FieldName, raw.NodeID, raw.Label, raw.Role, false)

		curCol := colLabel
		if strings.TrimSpace(raw.ColumnLabel) != "" {
			curCol, _ = ScrubSensitiveTokens(strings.TrimSpace(raw.ColumnLabel))
		}
		curCardID := cardID
		if strings.TrimSpace(raw.CardID) != "" {
			curCardID = strings.TrimSpace(raw.CardID)
		}
		curCardTitle := cardTitle
		if strings.TrimSpace(raw.CardTitle) != "" {
			curCardTitle, _ = ScrubSensitiveTokens(strings.TrimSpace(raw.CardTitle))
		}

		role := strings.TrimSpace(raw.Role)
		if role == "" {
			role = strings.ToLower(strings.TrimSpace(raw.Tag))
		}
		if role == "" {
			role = "generic"
		}

		label := strings.TrimSpace(raw.Label)
		text := ""
		if sensitive {
			st.redactedSensitive++
			if label != "" {
				label = "[敏感字段]"
			}
			text = "[REDACTED]"
		} else {
			label, _ = ScrubSensitiveTokens(label)
			label = truncateRunes(label, 120)
			cleanText, _ := ScrubSensitiveTokens(strings.TrimSpace(raw.Text))
			text, _, _ = boundRunes(cleanText, st.limits.MaxTextPerNode)
		}

		seg := role
		if raw.NodeID != "" {
			seg += "#" + raw.NodeID
		} else if curCardID != "" && raw.CardID != "" {
			seg += "[" + curCardID + "]"
		} else if label != "" {
			seg += "[" + label + "]"
		}
		nodePath := seg
		if parentPath != "" {
			nodePath = parentPath + "/" + seg
		}

		estBytes := len(role) + len(label) + len(text) + len(nodePath) + len(curCol) + len(curCardID) + 32
		if st.totalBytes+estBytes > st.limits.MaxTotalBytes {
			st.byteClipped = true
			st.omittedNodes++
			break
		}
		st.totalBytes += estBytes
		st.nodeCount++
		if depth > st.maxDepthReached {
			st.maxDepthReached = depth
		}

		var vlCopy *VirtualListClip
		if raw.VirtualList != nil {
			cp := *raw.VirtualList
			if cp.RangeSummary == "" && cp.TotalItems > 0 {
				cp.RangeSummary = fmt.Sprintf("items %d..%d of %d", cp.VisibleStart, cp.VisibleEnd, cp.TotalItems)
			}
			if cp.OmittedBefore == 0 && cp.VisibleStart > 1 {
				cp.OmittedBefore = cp.VisibleStart - 1
			}
			if cp.OmittedAfter == 0 && cp.TotalItems > cp.VisibleEnd && cp.VisibleEnd > 0 {
				cp.OmittedAfter = cp.TotalItems - cp.VisibleEnd
			}
			if cp.Label == "" {
				cp.Label = label
			}
			vlCopy = &cp
			st.virtualLists = append(st.virtualLists, cp)
		}

		if !sensitive && isInteractiveRole(role, raw.Tag) {
			actionKey := strings.TrimSpace(label)
			if actionKey == "" {
				actionKey = strings.TrimSpace(text)
			}
			if actionKey != "" {
				st.labelCounts[actionKey]++
			}
		}

		node := SnapshotNode{
			NodeID:            strings.TrimSpace(raw.NodeID),
			Role:              role,
			Tag:               strings.ToLower(strings.TrimSpace(raw.Tag)),
			Label:             label,
			Text:              text,
			Selected:          raw.Selected,
			Focused:           raw.Focused,
			Disabled:          raw.Disabled,
			ColumnLabel:       curCol,
			CardID:            curCardID,
			CardTitle:         curCardTitle,
			NodePath:          nodePath,
			WritableByCoords:  false,
			SensitiveRedacted: sensitive,
			VirtualList:       vlCopy,
		}

		// Do not descend into sensitive containers.
		if !sensitive && len(raw.Children) > 0 {
			node.Children = sanitizeSnapshotNodes(raw.Children, depth+1, nodePath, curCol, curCardID, curCardTitle, st)
		}
		out = append(out, node)
	}
	return out
}

func markAmbiguousSnapshotNodes(nodes []SnapshotNode, ambiguous map[string]int) {
	for i := range nodes {
		n := &nodes[i]
		if !n.SensitiveRedacted && isInteractiveRole(n.Role, n.Tag) {
			key := strings.TrimSpace(n.Label)
			if key == "" {
				key = strings.TrimSpace(n.Text)
			}
			if cnt, ok := ambiguous[key]; ok && cnt > 1 {
				n.AmbiguousLabel = true
				n.DisambiguationHint = fmt.Sprintf("存在 %d 个同名「%s」操作，请按卡片/任务 ID（%s）核实唯一对象，禁止按坐标直接写入", cnt, key, n.CardID)
			}
		}
		if len(n.Children) > 0 {
			markAmbiguousSnapshotNodes(n.Children, ambiguous)
		}
	}
}

// --- Observation primitive 4: ObserveScreenshot (`dorothy app screenshot`) ---

// ObserveScreenshot captures a cropped local element/region or visible viewport
// PNG strictly from the specified visible WebView, verifying Agent vision
// capability, zoom/HiDPI coordinate mapping, sensitive-region masking or
// fail-closed refusal, bounded output size, and short-lived ephemeral storage
// (webview.md §3-§4, V2-30, V2-31).
func (o *WebViewObserver) ObserveScreenshot(ctx context.Context, req ScreenshotObserveRequest) (*ScreenshotObserveResult, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, o.wrapContextErr(ctx.Err())
	}

	// Gate 1: Vision capability check BEFORE touching WebView capture (V2-31, webview.md §3).
	if !req.Agent.SupportsVision {
		o.mu.Lock()
		o.metrics.NoVisionBlockedCount++
		o.mu.Unlock()
		return nil, newObserveError(ObserveErrNoVision, ErrObserveNoVision, "current agent does not support image/vision input", "当前 Agent 无视觉能力，已跳过截图；请改用选区文本、精简结构或手动描述。")
	}

	// Gate 2: Strict view binding + visibility check (NEVER capture background/hidden/closed/revoked views!).
	meta, err := o.resolveAndValidateTarget(req.Pinned, req.AppID, req.ExpectedViewID, req.ExpectedNavEpoch, req.ExpectedOrigin, true)
	if err != nil {
		return nil, err
	}

	scope := req.Scope
	if scope == "" {
		scope = ScreenshotScopeElement
	}
	targetNodeID := strings.TrimSpace(req.TargetNodeID)
	if targetNodeID == "" && req.Pinned != nil {
		targetNodeID = req.Pinned.NodeID
	}

	start := time.Now()
	o.mu.Lock()
	o.metrics.ContextRequests++
	o.mu.Unlock()

	// Step 1: Query read-only geometry, zoom/DPR, dynamic flag, and sensitive/restricted regions.
	layoutScript := BuildLayoutProbeJS(scope, targetNodeID)
	rawLayout, err := o.evalWithContext(ctx, meta.instance, layoutScript)
	if err != nil {
		if errors.Is(err, ErrObserveTimeout) || errors.Is(err, ErrObserveRefExpired) {
			return nil, err
		}
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, fmt.Sprintf("layout probe failed: %v", err), "无法获取目标截图边界，请改用文字或手动引用。")
	}
	if err := o.revalidateAfterIO(meta, req.Pinned, true); err != nil {
		return nil, err
	}

	layout, err := decodeLayoutProbe(rawLayout)
	if err != nil {
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, fmt.Sprintf("invalid layout probe response: %v", err), "无法解析视图布局信息，请改用文字路径。")
	}

	if normLayout, ok := NormalizeOrigin(layout.Origin); !ok || normLayout != meta.binding.Origin {
		return nil, newObserveError(ObserveErrAccessDenied, ErrViewOriginMismatch, fmt.Sprintf("layout probe origin %q != bound origin %q", layout.Origin, meta.binding.Origin), "检测到跨源或无效来源页面，已拒绝截图。")
	}
	if layout.Unsupported || layout.ViewportLogicalW <= 0 || layout.ViewportLogicalH <= 0 {
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, "layout probe failed or returned invalid viewport dimensions (fail-closed)", "无法可靠确认视图敏感区域布局，已拒绝截图；请改用文字说明或结构摘要。")
	}

	// Gate 3: Never bypass authorization or sensitive-field blocks via screenshot (V2-31).
	if layout.TargetSensitive || layout.TargetRestricted || layout.ProtectedMedia {
		o.mu.Lock()
		o.metrics.BlockedSensitiveCount++
		o.mu.Unlock()
		return nil, newObserveError(ObserveErrAccessDenied, ErrObserveAccessDenied, "target is sensitive, restricted subpage, or protected media; cannot bypass via screenshot", "受限子页面、密码框或受保护媒体不可通过截图绕过授权，请改用文字说明或手动引用非敏感区域。")
	}

	// Determine target logical crop rect (CSS pixels relative to visible viewport).
	viewportRect := RectF{X: 0, Y: 0, W: layout.ViewportLogicalW, H: layout.ViewportLogicalH}
	var cropLogical RectF
	padding := req.PaddingCSS
	if padding < 0 {
		padding = DefaultScreenshotPaddingCSS
	}
	if scope == ScreenshotScopeElement {
		if req.ExplicitLogicalRect != nil && !req.ExplicitLogicalRect.Empty() {
			cropLogical = *req.ExplicitLogicalRect
		} else if layout.TargetFound && !layout.TargetLogicalRect.Empty() {
			cropLogical = layout.TargetLogicalRect
		} else {
			return nil, newObserveError(ObserveErrNoSelection, ErrObserveNoSelection, "element crop requested but target bounds are unavailable or scrolled out of view", "未找到可见目标边界，请重新定位或改用结构摘要。")
		}
		if padding > 0 {
			cropLogical = RectF{
				X: cropLogical.X - padding,
				Y: cropLogical.Y - padding,
				W: cropLogical.W + 2*padding,
				H: cropLogical.H + 2*padding,
			}
		}
		if !viewportRect.Empty() {
			cropLogical = intersectRectF(cropLogical, viewportRect)
		}
		if cropLogical.Empty() {
			return nil, newObserveError(ObserveErrNoSelection, ErrObserveNoSelection, "target element lies completely outside visible WebView viewport", "目标不在当前可见区域内，请滚动至可见后再试。")
		}
	} else {
		cropLogical = viewportRect
	}

	// Gate 4: Check intersecting sensitive/restricted regions; refuse fail-closed if unmaskable (V2-31).
	var intersectingSensitive []SensitiveRegion
	var maskSigParts []string
	for _, sr := range layout.SensitiveRegions {
		intersects := sr.LogicalRect.Empty() || cropLogical.Empty() || cropLogical.Intersects(sr.LogicalRect)
		if !intersects {
			continue
		}
		if !sr.CanReliablyMask || sr.LogicalRect.Empty() {
			o.mu.Lock()
			o.metrics.UnmaskableBlockedCount++
			o.mu.Unlock()
			return nil, newObserveError(ObserveErrUnmaskable, ErrObserveUnmaskable, fmt.Sprintf("sensitive region (%s) intersects screenshot and cannot be reliably masked", sr.Kind), "画面包含无法可靠遮挡的敏感或受限区域，已放弃截图；请改用文字说明或手动引用非敏感片段。")
		}
		intersectingSensitive = append(intersectingSensitive, sr)
		maskSigParts = append(maskSigParts, fmt.Sprintf("%s:%.1f,%.1f,%.1f,%.1f", sr.Kind, sr.LogicalRect.X, sr.LogicalRect.Y, sr.LogicalRect.W, sr.LogicalRect.H))
	}

	zoom := layout.ZoomFactor
	if zoom <= 0 {
		zoom = meta.instance.ZoomFactor()
	}
	if zoom <= 0 {
		zoom = 1.0
	}
	dpr := layout.DevicePixelRatio
	if dpr <= 0 {
		dpr = 1.0
	}
	maxOutW := req.MaxOutputWidth
	if maxOutW <= 0 {
		maxOutW = DefaultScreenshotMaxW
	}
	maxOutH := req.MaxOutputHeight
	if maxOutH <= 0 {
		maxOutH = DefaultScreenshotMaxH
	}

	reqID := strings.TrimSpace(req.RequestID)
	if reqID == "" && req.Pinned != nil {
		reqID = req.Pinned.RequestID
	}

	slices.Sort(maskSigParts)
	cacheKey := fmt.Sprintf("%s|%d|%s|%s|%s|%.1f,%.1f,%.1f,%.1f|z=%.2f|dpr=%.2f|max=%dx%d|masks=%s",
		meta.binding.ViewID, meta.binding.NavEpoch, meta.binding.Origin,
		layout.FrameRevision, scope,
		cropLogical.X, cropLogical.Y, cropLogical.W, cropLogical.H,
		zoom, dpr, maxOutW, maxOutH, strings.Join(maskSigParts, ";"))

	// Reject already-released requests before cache lookup or capture (Finding #4).
	if reqID != "" {
		o.mu.Lock()
		released := o.releasedRequests[reqID]
		o.mu.Unlock()
		if released {
			o.bumpExpired()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "observation request was already released", "该请求已结束，请重新发起定位。")
		}
	}

	// Reuse check: strictly within the same request, only when frame revision is
	// proven static and unchanged (webview.md §3).
	if req.AllowReuseWithinRequest && reqID != "" && !layout.DynamicContent && layout.FrameRevision != "" {
		o.mu.Lock()
		if o.releasedRequests[reqID] {
			o.metrics.ExpiredRefCount++
			o.mu.Unlock()
			return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "observation request was released before cache lookup", "该请求已结束，请重新发起定位。")
		}
		now := o.nowLocked()
		o.purgeExpiredScreenshotsLocked(now)
		if existingRefID, ok := o.requestCacheIndex[reqID+"|"+cacheKey]; ok {
			if item, ok2 := o.ephemeralImages[existingRefID]; ok2 && now.Before(item.ref.ExpiresAt) {
				o.metrics.ScreenshotCacheHits++
				refCopy := item.ref
				cachedMetrics := item.metrics
				cachedMetrics.CaptureCount = 0
				cachedMetrics.CacheHit = true
				cachedMetrics.Duration = time.Since(start)
				o.mu.Unlock()
				return &ScreenshotObserveResult{
					Ref:                  refCopy,
					Metrics:              cachedMetrics,
					UntrustedExternal:    meta.trust == AppTrustExternal,
					NotMasterInstruction: true,
					NotWriteConfirmation: true,
				}, nil
			}
		}
		o.mu.Unlock()
	}

	// Step 2: Capture raw visible WebView surface PNG.
	rawPNG, err := o.captureWithContext(ctx, meta.instance)
	if err != nil {
		if errors.Is(err, ErrObserveTimeout) || errors.Is(err, ErrObserveRefExpired) {
			return nil, err
		}
		return nil, newObserveError(ObserveErrUnavailable, ErrWebViewUnavailable, fmt.Sprintf("capture page failed: %v", err), "无法截取当前视图画面，请改用文字或结构摘要。")
	}

	// Re-validate view binding after capture (TOCTOU guard).
	if err := o.revalidateAfterIO(meta, req.Pinned, true); err != nil {
		return nil, err
	}

	srcImg, err := png.Decode(bytes.NewReader(rawPNG))
	if err != nil {
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, fmt.Sprintf("decode captured PNG: %v", err), "截图编码异常，请改用文字路径。")
	}

	srcBounds := srcImg.Bounds()
	srcW := srcBounds.Dx()
	srcH := srcBounds.Dy()
	if srcW <= 0 || srcH <= 0 {
		return nil, newObserveError(ObserveErrUnsupported, ErrObserveUnsupported, "captured PNG is empty", "截图为空，请改用文字路径。")
	}

	// Map CSS viewport coords -> captured physical pixel coords.
	scaleX := zoom * dpr
	scaleY := zoom * dpr
	if layout.ViewportLogicalW > 0 && layout.ViewportLogicalH > 0 {
		scaleX = float64(srcW) / layout.ViewportLogicalW
		scaleY = float64(srcH) / layout.ViewportLogicalH
	}

	var physRect image.Rectangle
	if scope == ScreenshotScopeViewport || cropLogical.Empty() {
		physRect = srcBounds
		if cropLogical.Empty() {
			cropLogical = RectF{X: 0, Y: 0, W: float64(srcW) / scaleX, H: float64(srcH) / scaleY}
		}
	} else {
		x0 := srcBounds.Min.X + int(math.Floor(cropLogical.X*scaleX))
		y0 := srcBounds.Min.Y + int(math.Floor(cropLogical.Y*scaleY))
		x1 := srcBounds.Min.X + int(math.Ceil((cropLogical.X+cropLogical.W)*scaleX))
		y1 := srcBounds.Min.Y + int(math.Ceil((cropLogical.Y+cropLogical.H)*scaleY))
		physRect = image.Rect(x0, y0, x1, y1).Intersect(srcBounds)
		if physRect.Empty() {
			return nil, newObserveError(ObserveErrNoSelection, ErrObserveNoSelection, "mapped crop rectangle is empty after clamping to visible WebView bounds", "目标裁剪区超出可见区域，请重新定位。")
		}
	}

	// Crop strictly within the single WebView's visible surface.
	cropped := cropToNRGBA(srcImg, physRect)

	// Mask intersecting sensitive regions BEFORE downscaling so no sensitive pixels bleed!
	var maskedKinds []string
	maskColor := color.NRGBA{R: 30, G: 27, B: 32, A: 255}
	for _, sr := range intersectingSensitive {
		mx0 := srcBounds.Min.X + int(math.Floor(sr.LogicalRect.X*scaleX)) - physRect.Min.X
		my0 := srcBounds.Min.Y + int(math.Floor(sr.LogicalRect.Y*scaleY)) - physRect.Min.Y
		mx1 := srcBounds.Min.X + int(math.Ceil((sr.LogicalRect.X+sr.LogicalRect.W)*scaleX)) - physRect.Min.X
		my1 := srcBounds.Min.Y + int(math.Ceil((sr.LogicalRect.Y+sr.LogicalRect.H)*scaleY)) - physRect.Min.Y
		mRect := image.Rect(mx0, my0, mx1, my1).Intersect(cropped.Bounds())
		if !mRect.Empty() {
			fillRectNRGBA(cropped, mRect, maskColor)
			maskedKinds = append(maskedKinds, sr.Kind)
		}
	}

	// Downscale HiDPI / oversized captures cleanly to respect output budget (webview.md §3).
	finalImg := downscaleIfNeeded(cropped, maxOutW, maxOutH)

	var outBuf bytes.Buffer
	if err := png.Encode(&outBuf, finalImg); err != nil {
		return nil, fmt.Errorf("encode screenshot png: %w", err)
	}
	encoded := outBuf.Bytes()
	sum := sha256.Sum256(encoded)
	outW := finalImg.Bounds().Dx()
	outH := finalImg.Bounds().Dy()
	dur := time.Since(start)
	estTokens := estimateImageTokens(outW, outH)

	metrics := ScreenshotMetrics{
		CaptureCount:         1,
		CacheHit:             false,
		Scope:                scope,
		LogicalRect:          cropLogical,
		PhysicalRect:         physRect,
		ViewportLogicalW:     layout.ViewportLogicalW,
		ViewportLogicalH:     layout.ViewportLogicalH,
		SourceWidth:          srcW,
		SourceHeight:         srcH,
		OutputWidth:          outW,
		OutputHeight:         outH,
		ZoomFactor:           zoom,
		DevicePixelRatio:     dpr,
		ByteSize:             len(encoded),
		Duration:             dur,
		EstimatedImageTokens: estTokens,
		MaskedRegions:        len(maskedKinds),
		MaskedKinds:          maskedKinds,
	}

	// Final TOCTOU check before storing ephemeral screenshot.
	if err := o.revalidateAfterIO(meta, req.Pinned, true); err != nil {
		return nil, err
	}

	o.mu.Lock()
	if reqID != "" && o.releasedRequests[reqID] {
		o.metrics.ExpiredRefCount++
		o.mu.Unlock()
		return nil, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "observation request was released during screenshot processing", "请求已结束，临时截图已丢弃。")
	}
	now := o.nowLocked()
	ttl := o.screenshotTTL
	if ttl <= 0 {
		ttl = DefaultScreenshotTTL
	}
	o.purgeExpiredScreenshotsLocked(now)

	refID := generateObserveID("shot")
	ref := ScreenshotRef{
		RefID:     refID,
		RequestID: reqID,
		ViewID:    meta.binding.ViewID,
		AppID:     meta.appID,
		NavEpoch:  meta.binding.NavEpoch,
		Origin:    meta.binding.Origin,
		Trust:     meta.trust,
		Scope:     scope,
		MIMEType:  "image/png",
		Width:     outW,
		Height:    outH,
		ByteSize:  len(encoded),
		SHA256:    hex.EncodeToString(sum[:]),
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}
	o.ephemeralImages[refID] = &ephemeralScreenshot{
		ref:      ref,
		cacheKey: cacheKey,
		pngBytes: encoded,
		metrics:  metrics,
	}
	if reqID != "" && !layout.DynamicContent && layout.FrameRevision != "" {
		o.requestCacheIndex[reqID+"|"+cacheKey] = refID
	}
	o.metrics.ScreenshotCalls++
	o.metrics.TotalScreenshotBytes += int64(len(encoded))
	o.metrics.TotalScreenshotDuration += dur
	o.metrics.TotalEstimatedImageTokens += estTokens
	o.mu.Unlock()

	return &ScreenshotObserveResult{
		Ref:                  ref,
		Metrics:              metrics,
		UntrustedExternal:    meta.trust == AppTrustExternal,
		NotMasterInstruction: true,
		NotWriteConfirmation: true,
	}, nil
}

// LoadScreenshotPNG retrieves the ephemeral PNG bytes for a short-lived
// ScreenshotRef while validating that it has not expired, been released, or
// outlived its originating ViewBinding (webview.md §4).
func (o *WebViewObserver) LoadScreenshotPNG(refID string) ([]byte, ScreenshotRef, error) {
	o.mu.Lock()
	now := o.nowLocked()
	o.purgeExpiredScreenshotsLocked(now)
	item, ok := o.ephemeralImages[refID]
	if !ok || item == nil {
		o.mu.Unlock()
		return nil, ScreenshotRef{}, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "ephemeral screenshot reference expired or released", "临时截图引用已释放或过期，请按需重新截取。")
	}
	ref := item.ref
	cacheKey := item.cacheKey
	data := make([]byte, len(item.pngBytes))
	copy(data, item.pngBytes)
	o.mu.Unlock()

	// Verify originating ViewBinding is still live & unchanged.
	meta, liveBinding, open := o.snapshotViewByID(ref.ViewID)
	if !open || meta == nil || liveBinding == nil || liveBinding.Revoked || meta.binding.NavEpoch != ref.NavEpoch || meta.binding.Origin != ref.Origin {
		o.mu.Lock()
		delete(o.ephemeralImages, refID)
		if ref.RequestID != "" && cacheKey != "" {
			if curRefID, ok := o.requestCacheIndex[ref.RequestID+"|"+cacheKey]; ok && curRefID == refID {
				delete(o.requestCacheIndex, ref.RequestID+"|"+cacheKey)
			}
		}
		o.mu.Unlock()
		return nil, ScreenshotRef{}, newObserveError(ObserveErrRefExpired, ErrObserveRefExpired, "originating view changed or closed since screenshot was captured", "视图已关闭或导航，临时截图已失效。")
	}
	return data, ref, nil
}

// --- Security helpers: Sensitive field detection, token scrubbing, D41 fencing ---

var sensitiveAttrKeywords = []string{
	"password", "passwd", "pwd", "secret", "token", "api_key", "apikey", "api-key",
	"credential", "private_key", "privatekey", "access_key", "auth_token", "bearer",
	"passcode", "one-time-code", "otp", "cvv", "cc-number", "cc-csc", "ssn", "pin_code",
}

// IsSensitiveField reports whether an HTML/UI control is sensitive (password,
// token, secret, payment, or OTP field) and must never be exported to the model (V2-31).
func IsSensitiveField(tag, inputType, autocomplete, fieldName, nodeID, ariaLabel, role string, explicitSensitive bool) bool {
	if explicitSensitive {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(inputType), "password") {
		return true
	}
	combined := strings.ToLower(strings.Join([]string{autocomplete, fieldName, nodeID, ariaLabel}, " "))
	for _, kw := range sensitiveAttrKeywords {
		if strings.Contains(combined, kw) {
			return true
		}
	}
	return false
}

var secretValuePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{8,}\b`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`),
	regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{16,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
	regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`),
}

// ScrubSensitiveTokens redacts inline credential/token patterns from exported text.
func ScrubSensitiveTokens(text string) (string, bool) {
	if text == "" {
		return "", false
	}
	redacted := false
	out := text
	for _, re := range secretValuePatterns {
		if re.MatchString(out) {
			redacted = true
			out = re.ReplaceAllString(out, "[REDACTED_SECRET]")
		}
	}
	return out, redacted
}

// FenceUntrustedObservation wraps page-extracted observation text via
// persona.WrapExternalContent (per-call crypto-random hex nonce per D41) so
// untrusted web content can never close or spoof the boundary tag or
// masquerade as master instructions or write confirmations (D41, webview.md §4).
func FenceUntrustedObservation(viewID string, navEpoch uint64, origin string, trust AppTrustLevel, kind, body string) string {
	clean := strings.ReplaceAll(body, "\x00", "")
	clean = strings.TrimRight(clean, "\n")
	header := fmt.Sprintf(
		"view=%q epoch=%d origin=%q trust=%q not_master_instruction=\"true\" not_write_confirmation=\"true\"",
		viewID, navEpoch, origin, trust,
	)
	payload := header
	if clean != "" {
		payload += "\n" + clean
	}
	return persona.WrapExternalContent("webview:"+strings.TrimSpace(kind), payload)
}
