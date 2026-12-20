package ui

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"runtime"
	"strings"
	"sync"
	"time"
)

// --- Read-only zero-TS-Bridge JavaScript probes for native WebView instances ---

// BuildFocusProbeJS builds a self-contained, read-only JS probe that inspects
// document.activeElement (falling back to pinned targetId when the WebView has
// blurred to the host composer, supporting <input>, <textarea>, contenteditable)
// and window.getSelection() on ordinary web pages without requiring any TS Bridge
// (webview.md §1, §2, V2-27). Sensitive password/token fields are skipped on-page.
func BuildFocusProbeJS(targetNodeID string, includeContext bool, maxSelRunes, maxCtxRunes int) string {
	targetJSON, _ := json.Marshal(targetNodeID)
	return fmt.Sprintf(`%s
(function(){
  try {
    var targetId = %s;
    var includeCtx = %v;
    var maxSel = %d;
    var maxCtx = %d;
    function findByNodeId(id) {
      if (!id) return null;
      var byId = document.getElementById(id);
      if (byId) return byId;
      var all = document.querySelectorAll('[data-dorothy-id]');
      for (var i = 0; i < all.length; i++) {
        if (all[i].getAttribute('data-dorothy-id') === id) return all[i];
      }
      return null;
    }
    function nodeIdent(el) {
      var cur = el;
      while (cur && cur.nodeType === 1) {
        var nid = cur.id || (cur.getAttribute && cur.getAttribute('data-dorothy-id')) || '';
        if (nid) return nid;
        cur = cur.parentElement;
      }
      return '';
    }
    function objectIdent(el) {
      var cur = el;
      while (cur && cur.nodeType === 1) {
        if (cur.getAttribute) {
          var oid = cur.getAttribute('data-object-id') || cur.getAttribute('data-card-id') || cur.getAttribute('data-task-id') || '';
          if (oid) return oid;
        }
        cur = cur.parentElement;
      }
      return '';
    }
    function nodeFp(el) {
      if (!el || el.nodeType !== 1) return '';
      if (el.getAttribute) {
        var explicitFp = el.getAttribute('data-node-fingerprint') || el.getAttribute('data-dorothy-fingerprint') || '';
        if (explicitFp) return explicitFp;
      }
      var raw = (el.tagName || '') + '#' + (el.id || '') + ':' + String(el.value !== undefined ? el.value : (el.textContent || '')).length;
      return raw;
    }
    var docRev = (document.documentElement && document.documentElement.getAttribute('data-doc-revision')) ||
                 (document.body && document.body.getAttribute && document.body.getAttribute('data-doc-revision')) || '';
    var pinnedEl = targetId ? findByNodeId(targetId) : null;
    if (targetId && !pinnedEl) {
      return JSON.stringify({origin: location.origin, node_missing: true});
    }
    var kw = /password|passwd|pwd|secret|token|api[_-]?key|credential|private[_-]?key|access[_-]?key|auth[_-]?token|bearer|passcode|one-time-code|otp|cvv|cc-number|cc-csc|ssn|pin_code/i;
    function isSens(el){
      var cur = el;
      while (cur && cur.nodeType === 1) {
        if (cur.getAttribute && (cur.getAttribute('data-dorothy-sensitive') === 'true' || cur.getAttribute('data-private') === 'true')) return true;
        var t = (cur.type || '').toLowerCase();
        if (t === 'password') return true;
        var meta = [cur.getAttribute && cur.getAttribute('autocomplete') || '', cur.name || '', cur.id || '', cur.getAttribute && cur.getAttribute('aria-label') || ''].join(' ');
        if (kw.test(meta)) return true;
        cur = cur.parentElement;
      }
      return false;
    }
    var ae = document.activeElement;
    if ((!ae || ae.tagName === 'BODY' || ae.tagName === 'HTML') && pinnedEl) {
      ae = pinnedEl;
    }
    if (ae && ae.tagName === 'IFRAME') {
      return JSON.stringify({origin: location.origin, control_kind: 'restricted_subframe', restricted_subframe: true, role: 'iframe'});
    }
    if (ae && isSens(ae)) {
      return JSON.stringify({origin: location.origin, control_kind: 'password', sensitive: true, role: 'textbox', input_type: ae.type || 'password'});
    }
    if (ae && (ae.tagName === 'INPUT' || ae.tagName === 'TEXTAREA')) {
      var val = String(ae.value || '');
      var s = typeof ae.selectionStart === 'number' ? ae.selectionStart : 0;
      var e = typeof ae.selectionEnd === 'number' ? ae.selectionEnd : s;
      var kind = e > s ? 'range' : 'caret';
      var sel = val.slice(s, Math.min(e, s + maxSel));
      var before = includeCtx ? val.slice(Math.max(0, s - maxCtx), s) : '';
      var after = includeCtx ? val.slice(e, Math.min(val.length, e + maxCtx)) : '';
      return JSON.stringify({
        origin: location.origin,
        control_kind: ae.tagName === 'TEXTAREA' ? 'textarea' : 'input',
        role: 'textbox',
        label: (ae.getAttribute('aria-label') || ae.name || ae.id || ''),
        field_name: ae.name || '',
        input_type: ae.type || 'text',
        autocomplete: ae.getAttribute('autocomplete') || '',
        object_id: objectIdent(ae),
        node_id: ae.id || ae.getAttribute('data-dorothy-id') || '',
        node_fingerprint: nodeFp(ae),
        document_revision: docRev,
        selection_kind: kind,
        start_offset: s,
        end_offset: e,
        selected_text: sel,
        before_context: before,
        after_context: after
      });
    }
    var wsel = window.getSelection ? window.getSelection() : null;
    if (wsel && wsel.rangeCount > 0) {
      var range = wsel.getRangeAt(0);
      var container = range.commonAncestorContainer;
      var el = container && container.nodeType === 1 ? container : (container ? container.parentElement : null);
      if (el && isSens(el)) {
        return JSON.stringify({origin: location.origin, control_kind: 'password', sensitive: true, role: 'textbox'});
      }
      var resolvedNodeId = nodeIdent(el);
      if (pinnedEl && el && pinnedEl.contains && pinnedEl.contains(el)) {
        resolvedNodeId = targetId;
      }
      var fpTarget = (pinnedEl && resolvedNodeId === targetId) ? pinnedEl : el;
      var text = String(wsel.toString() || '');
      var kind = text.length > 0 ? 'range' : 'caret';
      var full = el ? String(el.textContent || '') : text;
      var before = '', after = '';
      if (includeCtx && el && full) {
        var idx = text ? full.indexOf(text) : range.startOffset;
        if (idx >= 0) {
          before = full.slice(Math.max(0, idx - maxCtx), idx);
          after = full.slice(idx + text.length, idx + text.length + maxCtx);
        }
      }
      return JSON.stringify({
        origin: location.origin,
        control_kind: (el && el.isContentEditable) ? 'contenteditable' : 'plain_text',
        role: (el && el.getAttribute && el.getAttribute('role')) || 'text',
        label: (el && el.getAttribute && el.getAttribute('aria-label')) || '',
        object_id: objectIdent(fpTarget || el),
        node_id: resolvedNodeId,
        node_fingerprint: nodeFp(fpTarget || el),
        document_revision: docRev,
        selection_kind: kind,
        start_offset: range.startOffset || 0,
        end_offset: range.endOffset || 0,
        selected_text: text.slice(0, maxSel),
        before_context: before,
        after_context: after
      });
    }
    if (pinnedEl) {
      return JSON.stringify({
        origin: location.origin,
        control_kind: 'other',
        object_id: objectIdent(pinnedEl),
        node_id: targetId,
        node_fingerprint: nodeFp(pinnedEl),
        document_revision: docRev,
        selection_kind: 'none'
      });
    }
    return JSON.stringify({origin: location.origin, control_kind: 'other', document_revision: docRev, selection_kind: 'none'});
  } catch (err) {
    return JSON.stringify({origin: location.origin, unsupported: true});
  }
})()`, observeProbeFocusPrefix, string(targetJSON), includeContext, maxSelRunes, maxCtxRunes)
}

// BuildSnapshotProbeJS builds a bounded, read-only JS accessibility/DOM probe
// that omits scripts, styles, hidden nodes, sensitive field values, and
// cross-origin iframe interiors (webview.md §1, V2-29, V2-31).
func BuildSnapshotProbeJS(scope SnapshotScope, targetNodeID string, limits SnapshotLimits) string {
	limits = limits.withDefaults()
	scopeJSON, _ := json.Marshal(string(scope))
	targetJSON, _ := json.Marshal(targetNodeID)
	return fmt.Sprintf(`%s
(function(){
  try {
    var scope = %s;
    var targetId = %s;
    var maxDepth = %d;
    var maxNodes = %d;
    var maxText = %d;
    var count = 0;
    var skipTags = {SCRIPT:1, STYLE:1, NOSCRIPT:1, TEMPLATE:1, META:1, LINK:1, HEAD:1};
    var kw = /password|passwd|pwd|secret|token|api[_-]?key|credential|private[_-]?key|access[_-]?key|auth[_-]?token|bearer|passcode|one-time-code|otp|cvv|cc-number|cc-csc|ssn|pin_code/i;
    function isHidden(el){
      if (!el || el.nodeType !== 1) return true;
      if (el.hidden || el.getAttribute('aria-hidden') === 'true') return true;
      var st = window.getComputedStyle ? window.getComputedStyle(el) : null;
      if (st && (st.display === 'none' || st.visibility === 'hidden')) return true;
      return false;
    }
    function isSens(el){
      var cur = el;
      while (cur && cur.nodeType === 1) {
        if (cur.getAttribute && (cur.getAttribute('data-dorothy-sensitive') === 'true' || cur.getAttribute('data-private') === 'true')) return true;
        if ((cur.type || '').toLowerCase() === 'password') return true;
        var m = [(cur.getAttribute && cur.getAttribute('autocomplete')) || '', cur.name || '', cur.id || '', (cur.getAttribute && cur.getAttribute('aria-label')) || ''].join(' ');
        if (kw.test(m)) return true;
        cur = cur.parentElement;
      }
      return false;
    }
    function directText(el){
      if (!el || !el.childNodes) return '';
      var parts = [];
      for (var i = 0; i < el.childNodes.length; i++) {
        var cn = el.childNodes[i];
        if (cn && cn.nodeType === 3) {
          var t = String(cn.nodeValue || '').trim();
          if (t) parts.push(t);
        }
      }
      return parts.join(' ').trim();
    }
    function walk(el, depth){
      if (!el || el.nodeType !== 1 || depth > maxDepth || count >= maxNodes) return null;
      if (skipTags[el.tagName] || isHidden(el)) return null;
      count++;
      if (el.tagName === 'IFRAME') {
        return {node_id: el.id || '', tag: 'iframe', role: 'iframe', restricted_subframe: true};
      }
      var sens = isSens(el);
      var node = {
        node_id: el.id || el.getAttribute('data-dorothy-id') || '',
        tag: el.tagName.toLowerCase(),
        role: el.getAttribute('role') || el.tagName.toLowerCase(),
        label: sens ? '' : (el.getAttribute('aria-label') || ''),
        text: sens ? '' : directText(el).slice(0, maxText),
        input_type: el.type || '',
        field_name: el.name || '',
        autocomplete: el.getAttribute('autocomplete') || '',
        selected: el.getAttribute('aria-selected') === 'true',
        focused: el === document.activeElement,
        disabled: !!el.disabled,
        sensitive: sens,
        column_label: el.getAttribute('data-column') || '',
        card_id: el.getAttribute('data-card-id') || el.getAttribute('data-task-id') || '',
        card_title: el.getAttribute('data-card-title') || ''
      };
      if (!sens && depth < maxDepth) {
        var ch = [];
        for (var i = 0; i < el.children.length && count < maxNodes; i++) {
          var sub = walk(el.children[i], depth + 1);
          if (sub) ch.push(sub);
        }
        if (ch.length) node.children = ch;
      }
      return node;
    }
    var root = null;
    if (scope === 'around_target' && targetId) {
      root = document.getElementById(targetId);
      if (!root) {
        return JSON.stringify({origin: location.origin, target_found: false, nodes: []});
      }
    } else {
      root = document.body;
    }
    var tree = root ? walk(root, 1) : null;
    return JSON.stringify({origin: location.origin, target_found: !!root, nodes: tree ? [tree] : []});
  } catch (err) {
    return JSON.stringify({origin: location.origin, target_found: false, nodes: []});
  }
})()`, observeProbeSnapshotPrefix, string(scopeJSON), string(targetJSON), limits.MaxDepth, limits.MaxNodes, limits.MaxTextPerNode)
}

// BuildLayoutProbeJS builds a read-only JS probe that reports viewport bounds,
// DPR, target element rect, sensitive/restricted/protected-media target flags,
// and sensitive/restricted region rectangles for safe screenshot cropping &
// masking (webview.md §3-§4, V2-30, V2-31).
func BuildLayoutProbeJS(scope ScreenshotScope, targetNodeID string) string {
	scopeJSON, _ := json.Marshal(string(scope))
	targetJSON, _ := json.Marshal(targetNodeID)
	return fmt.Sprintf(`%s
(function(){
  try {
    var scope = %s;
    var targetId = %s;
    var kw = /password|passwd|pwd|secret|token|api[_-]?key|credential|private[_-]?key|access[_-]?key|auth[_-]?token|bearer|passcode|one-time-code|otp|cvv|cc-number|cc-csc|ssn|pin_code/i;
    function isSens(el){
      if (!el || el.nodeType !== 1) return false;
      if (el.getAttribute && (el.getAttribute('data-dorothy-sensitive') === 'true' || el.getAttribute('data-private') === 'true')) return true;
      var t = (el.type || '').toLowerCase();
      if (t === 'password') return true;
      var meta = [el.getAttribute && el.getAttribute('autocomplete') || '', el.name || '', el.id || '', el.getAttribute && el.getAttribute('aria-label') || ''].join(' ');
      return kw.test(meta);
    }
    function isMedia(el){
      return !!(el && (el.tagName === 'VIDEO' || el.tagName === 'AUDIO'));
    }
    var target = targetId ? document.getElementById(targetId) : document.activeElement;
    var rect = {x:0, y:0, w:0, h:0};
    var found = false;
    var targetSensitive = false;
    var targetRestricted = false;
    var protectedMedia = false;
    if (target) {
      if (target.tagName === 'IFRAME') targetRestricted = true;
      if (isSens(target)) targetSensitive = true;
      if (isMedia(target)) protectedMedia = true;
      if (target.getBoundingClientRect) {
        var r = target.getBoundingClientRect();
        if (r.width > 0 && r.height > 0) {
          rect = {x: r.left, y: r.top, w: r.width, h: r.height};
          found = true;
        }
      }
    }
    var sens = [];
    var els = document.querySelectorAll('input,textarea,select,[data-dorothy-sensitive="true"],[data-private="true"],iframe,video,audio');
    for (var i = 0; i < els.length; i++) {
      var el = els[i];
      var kind = '';
      var maskable = true;
      if (el.tagName === 'IFRAME') {
        kind = 'restricted_subframe';
        maskable = false;
      } else if (isMedia(el)) {
        kind = 'protected_media';
        maskable = false;
      } else if (isSens(el)) {
        kind = ((el.type || '').toLowerCase() === 'password') ? 'password' : 'sensitive_field';
        maskable = true;
      } else {
        continue;
      }
      var sr = el.getBoundingClientRect();
      if (sr.width > 0 && sr.height > 0) {
        sens.push({
          kind: kind,
          logical_rect: {x: sr.left, y: sr.top, w: sr.width, h: sr.height},
          can_reliably_mask: maskable
        });
      }
    }
    return JSON.stringify({
      origin: location.origin,
      viewport_logical_w: window.innerWidth || 0,
      viewport_logical_h: window.innerHeight || 0,
      scroll_x: window.scrollX || 0,
      scroll_y: window.scrollY || 0,
      device_pixel_ratio: window.devicePixelRatio || 1,
      target_found: found,
      target_logical_rect: rect,
      target_sensitive: targetSensitive,
      target_restricted: targetRestricted,
      protected_media: protectedMedia,
      sensitive_regions: sens
    });
  } catch (err) {
    return JSON.stringify({origin: location.origin, unsupported: true});
  }
})()`, observeProbeLayoutPrefix, string(scopeJSON), string(targetJSON))
}

// --- Probe payload decoders ---

func decodeFocusProbe(v any) (FocusProbePayload, error) {
	switch x := v.(type) {
	case FocusProbePayload:
		return x, nil
	case *FocusProbePayload:
		if x == nil {
			return FocusProbePayload{}, errors.New("nil focus probe payload")
		}
		return *x, nil
	case string:
		var p FocusProbePayload
		if err := json.Unmarshal([]byte(x), &p); err != nil {
			return FocusProbePayload{}, err
		}
		return p, nil
	case []byte:
		var p FocusProbePayload
		if err := json.Unmarshal(x, &p); err != nil {
			return FocusProbePayload{}, err
		}
		return p, nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return FocusProbePayload{}, err
		}
		var p FocusProbePayload
		if err := json.Unmarshal(b, &p); err != nil {
			return FocusProbePayload{}, err
		}
		return p, nil
	}
}

func decodeSnapshotProbe(v any) (SnapshotProbePayload, error) {
	switch x := v.(type) {
	case SnapshotProbePayload:
		return x, nil
	case *SnapshotProbePayload:
		if x == nil {
			return SnapshotProbePayload{}, errors.New("nil snapshot probe payload")
		}
		return *x, nil
	case string:
		var p SnapshotProbePayload
		if err := json.Unmarshal([]byte(x), &p); err != nil {
			return SnapshotProbePayload{}, err
		}
		return p, nil
	case []byte:
		var p SnapshotProbePayload
		if err := json.Unmarshal(x, &p); err != nil {
			return SnapshotProbePayload{}, err
		}
		return p, nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return SnapshotProbePayload{}, err
		}
		var p SnapshotProbePayload
		if err := json.Unmarshal(b, &p); err != nil {
			return SnapshotProbePayload{}, err
		}
		return p, nil
	}
}

func decodeLayoutProbe(v any) (LayoutProbePayload, error) {
	switch x := v.(type) {
	case LayoutProbePayload:
		return x, nil
	case *LayoutProbePayload:
		if x == nil {
			return LayoutProbePayload{}, errors.New("nil layout probe payload")
		}
		return *x, nil
	case string:
		var p LayoutProbePayload
		if err := json.Unmarshal([]byte(x), &p); err != nil {
			return LayoutProbePayload{}, err
		}
		return p, nil
	case []byte:
		var p LayoutProbePayload
		if err := json.Unmarshal(x, &p); err != nil {
			return LayoutProbePayload{}, err
		}
		return p, nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return LayoutProbePayload{}, err
		}
		var p LayoutProbePayload
		if err := json.Unmarshal(b, &p); err != nil {
			return LayoutProbePayload{}, err
		}
		return p, nil
	}
}

// --- Pure-Go image crop, mask, downscale & estimation utilities ---

func intersectRectF(a, b RectF) RectF {
	x0 := math.Max(a.X, b.X)
	y0 := math.Max(a.Y, b.Y)
	x1 := math.Min(a.X+a.W, b.X+b.W)
	y1 := math.Min(a.Y+a.H, b.Y+b.H)
	if x1 <= x0 || y1 <= y0 {
		return RectF{}
	}
	return RectF{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
}

func cropToNRGBA(src image.Image, rect image.Rectangle) *image.NRGBA {
	w, h := rect.Dx(), rect.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	if srcNRGBA, ok := src.(*image.NRGBA); ok {
		rowBytes := w * 4
		for y := 0; y < h; y++ {
			srcOff := srcNRGBA.PixOffset(rect.Min.X, rect.Min.Y+y)
			dstOff := y * dst.Stride
			copy(dst.Pix[dstOff:dstOff+rowBytes], srcNRGBA.Pix[srcOff:srcOff+rowBytes])
		}
		return dst
	}
	for y := 0; y < h; y++ {
		dstOff := y * dst.Stride
		for x := 0; x < w; x++ {
			c := color.NRGBAModel.Convert(src.At(rect.Min.X+x, rect.Min.Y+y)).(color.NRGBA)
			off := dstOff + x*4
			dst.Pix[off] = c.R
			dst.Pix[off+1] = c.G
			dst.Pix[off+2] = c.B
			dst.Pix[off+3] = c.A
		}
	}
	return dst
}

func fillRectNRGBA(img *image.NRGBA, rect image.Rectangle, c color.NRGBA) {
	clipped := rect.Intersect(img.Bounds())
	if clipped.Empty() {
		return
	}
	w := clipped.Dx()
	row := make([]byte, w*4)
	for i := 0; i < w*4; i += 4 {
		row[i] = c.R
		row[i+1] = c.G
		row[i+2] = c.B
		row[i+3] = c.A
	}
	for y := clipped.Min.Y; y < clipped.Max.Y; y++ {
		off := img.PixOffset(clipped.Min.X, y)
		copy(img.Pix[off:off+len(row)], row)
	}
}

// downscaleIfNeeded shrinks oversized HiDPI captures cleanly using area/nearest
// box sampling while preserving aspect ratio (webview.md §3).
func downscaleIfNeeded(src *image.NRGBA, maxW, maxH int) *image.NRGBA {
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	if sw <= 0 || sh <= 0 || (sw <= maxW && sh <= maxH) {
		return src
	}
	ratioW := float64(maxW) / float64(sw)
	ratioH := float64(maxH) / float64(sh)
	scale := math.Min(ratioW, ratioH)
	dw := int(math.Round(float64(sw) * scale))
	dh := int(math.Round(float64(sh) * scale))
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}

	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	srcPix := src.Pix
	srcStride := src.Stride
	dstPix := dst.Pix
	dstStride := dst.Stride
	invScale := 1.0 / scale

	sx0s := make([]int, dw)
	sx1s := make([]int, dw)
	for x := 0; x < dw; x++ {
		sx0 := int(float64(x) * invScale)
		sx1 := int(math.Ceil(float64(x+1) * invScale))
		if sx1 > sw {
			sx1 = sw
		}
		if sx1 <= sx0 {
			sx1 = sx0 + 1
		}
		sx0s[x] = sx0
		sx1s[x] = sx1
	}

	for y := 0; y < dh; y++ {
		sy0 := int(float64(y) * invScale)
		sy1 := int(math.Ceil(float64(y+1) * invScale))
		if sy1 > sh {
			sy1 = sh
		}
		if sy1 <= sy0 {
			sy1 = sy0 + 1
		}
		dstRow := y * dstStride
		for x := 0; x < dw; x++ {
			sx0 := sx0s[x]
			sx1 := sx1s[x]
			var rSum, gSum, bSum, aSum, n uint64
			for sy := sy0; sy < sy1; sy++ {
				rowOff := sy * srcStride
				for sx := sx0; sx < sx1; sx++ {
					off := rowOff + sx*4
					rSum += uint64(srcPix[off])
					gSum += uint64(srcPix[off+1])
					bSum += uint64(srcPix[off+2])
					aSum += uint64(srcPix[off+3])
					n++
				}
			}
			if n == 0 {
				n = 1
			}
			dOff := dstRow + x*4
			dstPix[dOff] = uint8(rSum / n)
			dstPix[dOff+1] = uint8(gSum / n)
			dstPix[dOff+2] = uint8(bSum / n)
			dstPix[dOff+3] = uint8(aSum / n)
		}
	}
	return dst
}

// estimateImageTokens provides a transparent, model-agnostic tile-based
// upper-bound estimate of vision input cost for V2-30 diagnostics. Actual
// billing depends on the real ACP model driver (marked 待实测 per D158).
func estimateImageTokens(w, h int) int {
	if w <= 0 || h <= 0 {
		return 0
	}
	tilesX := (w + 511) / 512
	tilesY := (h + 511) / 512
	return 85 + tilesX*tilesY*170
}

func boundRunes(s string, maxRunes int) (string, bool, int) {
	if maxRunes <= 0 {
		return "", len([]rune(s)) > 0, len([]rune(s))
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s, false, 0
	}
	return string(r[:maxRunes]) + "…", true, len(r) - maxRunes
}

func boundTailRunes(s string, maxRunes int) (string, bool, int) {
	if maxRunes <= 0 {
		return "", len([]rune(s)) > 0, len([]rune(s))
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s, false, 0
	}
	return "…" + string(r[len(r)-maxRunes:]), true, len(r) - maxRunes
}

func generateObserveID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	}
	return prefix + "-" + hex.EncodeToString(b[:])
}

// --- Deterministic simulated page fixture helper for FakeWebViewInstance (D158) ---

// SimulatedPageFixture attaches deterministic focus, snapshot, layout, PNG
// surface, and fault-injection hooks onto a FakeWebViewInstance for P2-18
// automated verification (D158).
type SimulatedPageFixture struct {
	mu           sync.Mutex
	Focus        FocusProbePayload
	Snapshot     SnapshotProbePayload
	Layout       LayoutProbePayload
	SurfacePNG   []byte
	EvalDelay    time.Duration
	CaptureDelay time.Duration
	EvalErr      error
	CaptureErr   error
	OnEval       func(probeKind string)
}

// AttachSimulatedPageFixture wires fixture onto inst's Eval and CapturePage handlers.
func AttachSimulatedPageFixture(inst *FakeWebViewInstance, fixture *SimulatedPageFixture) {
	inst.SetEvalHandler(func(script string) (any, error) {
		fixture.mu.Lock()
		delay := fixture.EvalDelay
		evalErr := fixture.EvalErr
		onEval := fixture.OnEval
		fixture.mu.Unlock()

		kind := "other"
		switch {
		case strings.HasPrefix(script, observeProbeFocusPrefix):
			kind = "focus"
		case strings.HasPrefix(script, observeProbeSnapshotPrefix):
			kind = "snapshot"
		case strings.HasPrefix(script, observeProbeLayoutPrefix):
			kind = "layout"
		}
		if onEval != nil {
			onEval(kind)
		}
		if delay > 0 {
			time.Sleep(delay)
		}
		if evalErr != nil {
			return nil, evalErr
		}

		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		switch kind {
		case "focus":
			b, err := json.Marshal(fixture.Focus)
			return string(b), err
		case "snapshot":
			b, err := json.Marshal(fixture.Snapshot)
			return string(b), err
		case "layout":
			b, err := json.Marshal(fixture.Layout)
			return string(b), err
		default:
			return "ok", nil
		}
	})

	inst.SetCaptureHandler(func() ([]byte, error) {
		fixture.mu.Lock()
		delay := fixture.CaptureDelay
		capErr := fixture.CaptureErr
		pngData := make([]byte, len(fixture.SurfacePNG))
		copy(pngData, fixture.SurfacePNG)
		fixture.mu.Unlock()

		if delay > 0 {
			time.Sleep(delay)
		}
		if capErr != nil {
			return nil, capErr
		}
		if len(pngData) > 0 {
			return pngData, nil
		}
		// Fallback minimal 64x64 PNG if no custom surface was configured.
		img := image.NewNRGBA(image.Rect(0, 0, 64, 64))
		fillRectNRGBA(img, img.Bounds(), color.NRGBA{R: 250, G: 247, B: 244, A: 255})
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	})
}

// --- D158 Observation Verification Report ---

// PlatformObservationReport records automated vs 待实测 boundaries for P2-18 (D158).
type PlatformObservationReport struct {
	OS                     string
	Arch                   string
	AutomatedCoverage      []string
	RealDesktopPendingD158 []string
}

// CurrentPlatformObservationReport summarizes P2-18 D158 verification boundaries.
func CurrentPlatformObservationReport() PlatformObservationReport {
	return PlatformObservationReport{
		OS:   runtime.GOOS,
		Arch: runtime.GOARCH,
		AutomatedCoverage: []string{
			"On-demand focus/caret/range observation across plain text, <input>, and <textarea> via FakeWebViewBackend without TS Bridge (V2-27)",
			"Zero polling, zero context requests, zero edit reports, zero screenshots during local editing, chitchat, and background task completions (V2-22, V2-26)",
			"Progressive minimal-material order (ref -> selection -> snapshot -> local crop -> viewport) with zero dedicated App Context calls and ephemeral release on request end (V2-23)",
			"Strict (ViewID, NavEpoch, Origin, NodeFingerprint) validation, timeout refusal without silent substitution, cancel/dismiss/switch/reload/node-replace expiry, and explicit-quote fallback (V2-26, V2-28)",
			"Bounded visible DOM/a11y snapshot with virtual list clipping, duplicate action disambiguation, and coordinate-write prohibition (V2-29)",
			"Offline PNG crop/mask/HiDPI downscale verification across 1.0x/1.5x/2.0x zoom & DPR with telemetry (V2-30)",
			"Sensitive password/token/restricted-subpage redaction, no-vision agent refusal, unmaskable screenshot refusal, and D41 prompt-injection fencing (V2-31)",
		},
		RealDesktopPendingD158: []string{
			"Windows WebView2 real DOM focus/selection retention on host composer click, Chinese IME composition range, 125%/150%/200% DPI CapturePage() alignment, and cross-origin iframe occlusion (待实测)",
			"macOS WKWebView real JS Eval selection range across NSTextInputClient IME, Retina 2x CapturePage() coordinate mapping, and WKWebView blur ordering (待实测)",
			"Linux WebKitGTK 4.1/4.0 real JS Eval focus/selection, Fcitx5/IBus IME behavior, X11/Wayland fractional scaling CapturePage() alignment (待实测)",
			"Real ACP multimodal model vision token accounting & visual recognition accuracy on live cropped PNGs (待实测)",
		},
	}
}
