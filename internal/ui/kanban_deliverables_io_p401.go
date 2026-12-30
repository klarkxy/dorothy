package ui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"
)

// --- On-Demand Chunked Reading & External Tool Opening (P4-01 step 3) ---

// ReadFileSlice performs an O(limit) bounded, on-demand chunk read of the live
// file bound to diffSessionID using Seek + LimitReader so large files never load
// wholly into memory. Binary and missing files degrade cleanly.
func (d *KanbanDeliverablesController) ReadFileSlice(diffSessionID string, offsetBytes, limitBytes int64) (FileSliceResult, error) {
	sess, ok := d.DiffSession(diffSessionID)
	if !ok {
		return FileSliceResult{}, fmt.Errorf("%w: %s", ErrDiffSessionNotFound, diffSessionID)
	}
	if offsetBytes < 0 {
		offsetBytes = 0
	}
	if limitBytes <= 0 {
		limitBytes = d.defaultSliceSize
	}
	if limitBytes > MaxFileSliceBytes {
		limitBytes = MaxFileSliceBytes
	}

	if sess.IsBinary {
		return FileSliceResult{
			DiffSessionID:  sess.DiffSessionID,
			FilePath:       sess.FilePath,
			TotalBytes:     sess.OpenedSizeBytes,
			IsBinary:       true,
			DegradedReason: "binary_file",
		}, ErrDeliverableBinaryFile
	}

	allowedRoots := nonEmptyPaths(sess.WorkCopyPath, sess.SourceRootPath, sess.ArchiveDir)
	resolved, within := resolvePathWithinRoots(sess.LivePath, allowedRoots)
	if !within || resolved == "" {
		return FileSliceResult{}, ErrDeliverablePathOutOfScope
	}

	f, err := os.Open(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return FileSliceResult{
				DiffSessionID:  sess.DiffSessionID,
				FilePath:       sess.FilePath,
				IsMissing:      true,
				DegradedReason: "file_missing",
			}, ErrDeliverableFileMissing
		}
		return FileSliceResult{}, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return FileSliceResult{}, err
	}
	total := info.Size()
	if offsetBytes > total {
		offsetBytes = total
	}
	if _, err := f.Seek(offsetBytes, io.SeekStart); err != nil {
		return FileSliceResult{}, err
	}

	buf := make([]byte, limitBytes)
	n, rErr := io.ReadFull(f, buf)
	if rErr != nil && !errors.Is(rErr, io.EOF) && !errors.Is(rErr, io.ErrUnexpectedEOF) {
		return FileSliceResult{}, rErr
	}
	chunk := buf[:n]

	// Guard against live file having turned binary after open.
	if offsetBytes == 0 && isBinaryBytesP401(chunk) {
		return FileSliceResult{
			DiffSessionID:  sess.DiffSessionID,
			FilePath:       sess.FilePath,
			TotalBytes:     total,
			IsBinary:       true,
			DegradedReason: "binary_file",
		}, ErrDeliverableBinaryFile
	}

	// Trim any partial trailing UTF-8 sequence when reading a mid-file slice.
	validLen := trimTrailingPartialUTF8(chunk)
	chunk = chunk[:validLen]
	nextOffset := offsetBytes + int64(len(chunk))
	hasMore := nextOffset < total

	d.mu.Lock()
	d.metrics.SliceReadsCount++
	d.metrics.BytesReadTotal += int64(len(chunk))
	d.nav.FileSliceOffsetBytes = offsetBytes
	d.mu.Unlock()

	return FileSliceResult{
		DiffSessionID: sess.DiffSessionID,
		FilePath:      sess.FilePath,
		OffsetBytes:   offsetBytes,
		LengthBytes:   int64(len(chunk)),
		TotalBytes:    total,
		HasMore:       hasMore,
		NextOffset:    nextOffset,
		Content:       string(chunk),
		Truncated:     hasMore || offsetBytes > 0,
	}, nil
}

// ReadDiffSlice returns a bounded line slice from the archived unified diff bound
// to diffSessionID so huge diffs page smoothly without loading everything at once.
func (d *KanbanDeliverablesController) ReadDiffSlice(diffSessionID string, startLine, maxLines int) (DiffSliceResult, error) {
	sess, ok := d.DiffSession(diffSessionID)
	if !ok {
		return DiffSliceResult{}, fmt.Errorf("%w: %s", ErrDiffSessionNotFound, diffSessionID)
	}
	if startLine < 0 {
		startLine = 0
	}
	if maxLines <= 0 {
		maxLines = DefaultDiffSliceLines
	}
	lines := splitDiffLines(sess.ArchivedFileDiff)
	total := len(lines)
	if startLine > total {
		startLine = total
	}
	end := startLine + maxLines
	if end > total {
		end = total
	}
	window := slices.Clone(lines[startLine:end])
	var bytesCount int64
	for _, ln := range window {
		bytesCount += int64(len(ln)) + 1
	}

	d.mu.Lock()
	d.metrics.SliceReadsCount++
	d.metrics.BytesReadTotal += bytesCount
	d.nav.DiffSliceStartLine = startLine
	d.mu.Unlock()

	return DiffSliceResult{
		DiffSessionID: sess.DiffSessionID,
		FilePath:      sess.FilePath,
		StartLine:     startLine,
		EndLine:       end,
		TotalLines:    total,
		HasMore:       end < total,
		Lines:         window,
		Truncated:     end < total || startLine > 0,
	}, nil
}

// OpenInOriginalTool opens the file bound to diffSessionID (or a validated task
// deliverable path) in the requested external tool, strictly enforcing path
// containment and degrading honestly when the tool or file is unavailable (P4-01 step 3).
func (d *KanbanDeliverablesController) OpenInOriginalTool(
	ctx context.Context,
	diffSessionID string,
	toolID string,
	line int,
) (ExternalToolOpenResult, error) {
	sess, ok := d.DiffSession(diffSessionID)
	if !ok {
		return ExternalToolOpenResult{}, fmt.Errorf("%w: %s", ErrDiffSessionNotFound, diffSessionID)
	}
	if strings.TrimSpace(toolID) == "" {
		toolID = d.preferredToolID
	}
	allowedRoots := nonEmptyPaths(sess.WorkCopyPath, sess.SourceRootPath, sess.ArchiveDir)
	resolved, within := resolvePathWithinRoots(sess.LivePath, allowedRoots)
	if !within || resolved == "" {
		return ExternalToolOpenResult{
			Opened:       false,
			TargetPath:   sess.LivePath,
			Degraded:     true,
			ErrorCode:    "path_out_of_scope",
			FallbackHint: "目标路径超出当前任务授权的工作副本范围，拒绝调用外部工具。",
		}, ErrDeliverablePathOutOfScope
	}
	res, err := d.launcher.Open(ctx, toolID, resolved, line)
	if err != nil || res.Degraded {
		d.mu.Lock()
		d.metrics.ExternalToolDegraded++
		d.recordTraceLocked("open_external_degraded", fmt.Sprintf("tool=%s code=%s", res.Tool.ToolID, res.ErrorCode))
		d.mu.Unlock()
	} else {
		d.mu.Lock()
		d.recordTraceLocked("open_external_ok", fmt.Sprintf("tool=%s file=%s", res.Tool.ToolID, sess.FilePath))
		d.mu.Unlock()
	}
	return res, err
}

// --- Stale Write-Back & Concurrent File Mutation Protection (V4-01) ---

// CheckDiffFreshness re-verifies the live file on disk and latest archived artifact
// version against the snapshot captured when diffSessionID was opened, producing
// an explicit old-vs-new unified diff whenever the file changed (V4-01).
func (d *KanbanDeliverablesController) CheckDiffFreshness(diffSessionID string) (DiffFreshnessReport, error) {
	sess, ok := d.DiffSession(diffSessionID)
	if !ok {
		return DiffFreshnessReport{}, fmt.Errorf("%w: %s", ErrDiffSessionNotFound, diffSessionID)
	}

	report := DiffFreshnessReport{
		DiffSessionID:         sess.DiffSessionID,
		TaskID:                sess.TaskID,
		FilePath:              sess.FilePath,
		Fresh:                 true,
		OpenedArtifactVersion: sess.ArtifactVersion,
		LatestArtifactVersion: sess.ArtifactVersion,
		OpenedSHA256:          sess.OpenedSHA256,
		CurrentSHA256:         sess.OpenedSHA256,
		CurrentDraftPreserved: true,
	}

	// 1. Check if a newer artifact version was archived for this task.
	if provider := d.getProvider(); provider != nil {
		if bundles, err := provider.ListWorkCopyArtifacts(sess.TaskID, ""); err == nil {
			for _, b := range bundles {
				if b.ArtifactVersion > report.LatestArtifactVersion {
					report.LatestArtifactVersion = b.ArtifactVersion
				}
			}
		}
	}
	if report.LatestArtifactVersion > report.OpenedArtifactVersion {
		report.ArtifactVersionChanged = true
		report.Fresh = false
	}

	// 2. Check live disk file hash & content inside authorized task roots.
	allowedRoots := nonEmptyPaths(sess.WorkCopyPath, sess.SourceRootPath, sess.ArchiveDir)
	resolved, within := resolvePathWithinRoots(sess.LivePath, allowedRoots)
	if within && resolved != "" {
		info, sErr := os.Stat(resolved)
		if sErr != nil {
			if sess.Status != "deleted" {
				report.DiskFileMissing = true
				report.Fresh = false
				report.CurrentSHA256 = ""
				if sess.OpenedContent != "" {
					report.OldVsNewDiff = BuildUnifiedDiff(
						fmt.Sprintf("%s@opened-v%d", sess.FilePath, sess.ArtifactVersion),
						fmt.Sprintf("%s@missing", sess.FilePath),
						sess.OpenedContent,
						"",
					)
				}
			}
		} else if !info.IsDir() {
			if curHash, hErr := sha256FileP401(resolved); hErr == nil {
				report.CurrentSHA256 = curHash
				if sess.OpenedSHA256 != "" && curHash != sess.OpenedSHA256 {
					report.DiskFileChanged = true
					report.Fresh = false
					if !sess.IsBinary && info.Size() <= d.largeFileThresh {
						if curRaw, rErr := os.ReadFile(resolved); rErr == nil {
							curStr := string(curRaw)
							report.CurrentContentPreview = truncateRunes(curStr, 600)
							report.OldVsNewDiff = BuildUnifiedDiff(
								fmt.Sprintf("%s@opened-v%d", sess.FilePath, sess.ArtifactVersion),
								fmt.Sprintf("%s@current-disk", sess.FilePath),
								sess.OpenedContent,
								curStr,
							)
						}
					} else {
						report.OldVsNewDiff = fmt.Sprintf("--- %s@opened-v%d (size=%d sha256=%s)\n+++ %s@current-disk (size=%d sha256=%s)\n@@ large/binary content changed on disk; current file preserved @@",
							sess.FilePath, sess.ArtifactVersion, sess.OpenedSizeBytes, sess.OpenedSHA256,
							sess.FilePath, info.Size(), curHash,
						)
					}
				}
			}
		}
	}

	if !report.Fresh {
		var reasons []string
		if report.DiskFileMissing {
			reasons = append(reasons, "目标文件已从磁盘缺失")
		} else if report.DiskFileChanged {
			reasons = append(reasons, "目标文件在打开差异后继续发生了变化")
		}
		if report.ArtifactVersionChanged {
			reasons = append(reasons, fmt.Sprintf("任务已有更新的产物版本 v%d（当前引用为 v%d）", report.LatestArtifactVersion, report.OpenedArtifactVersion))
		}
		report.Guidance = strings.Join(reasons, "；") + "。已保留当前现稿并展示新旧版本差异，请先核对再重新定位。"
	}

	return report, nil
}

// AttemptDiffWriteBack performs optimistic version + SHA256 checked write-back.
// If the file mutated concurrently on disk OR the expected artifact version / hash
// is stale, it REFUSES to overwrite, preserves the current draft/file on disk
// untouched, records a DiffWriteConflict, and returns both old-vs-new and
// current-vs-proposed unified diffs (V4-01).
func (d *KanbanDeliverablesController) AttemptDiffWriteBack(
	ctx context.Context,
	req DiffWriteBackRequest,
) (DiffWriteBackResult, error) {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()

	sess, ok := d.DiffSession(req.DiffSessionID)
	if !ok {
		return DiffWriteBackResult{}, fmt.Errorf("%w: %s", ErrDiffSessionNotFound, req.DiffSessionID)
	}
	if sess.IsBinary {
		return DiffWriteBackResult{
			Applied:               false,
			Status:                CollabStatusConflict,
			ConflictReason:        "binary_or_readonly",
			TaskID:                sess.TaskID,
			FilePath:              sess.FilePath,
			OpenedArtifactVersion: sess.ArtifactVersion,
			CurrentDraftPreserved: true,
			UserMessage:           "二进制文件不支持文本写回，已保留原文件。",
		}, ErrDeliverableBinaryFile
	}

	allowedRoots := nonEmptyPaths(sess.WorkCopyPath, sess.SourceRootPath)
	resolved, within := resolvePathWithinRoots(sess.LivePath, allowedRoots)
	if !within || resolved == "" {
		return DiffWriteBackResult{
			Applied:               false,
			Status:                CollabStatusTargetInvalid,
			ConflictReason:        "path_out_of_scope",
			TaskID:                sess.TaskID,
			FilePath:              sess.FilePath,
			CurrentDraftPreserved: true,
			UserMessage:           "目标路径超出当前任务授权的工作副本范围，拒绝写回。",
		}, ErrDeliverablePathOutOfScope
	}

	fresh, err := d.CheckDiffFreshness(sess.DiffSessionID)
	if err != nil {
		return DiffWriteBackResult{}, err
	}

	expVer := req.ExpectedArtifactVersion
	if expVer <= 0 {
		expVer = sess.ArtifactVersion
	}
	expHash := strings.TrimSpace(req.ExpectedFileSHA256)
	if expHash == "" {
		expHash = sess.OpenedSHA256
	}

	// Read current disk content (bounded) for conflict diffing without mutating anything.
	var currentDiskText string
	var currentDiskHash string
	diskMissing := false
	if info, sErr := os.Stat(resolved); sErr != nil {
		diskMissing = true
	} else if !info.IsDir() {
		if h, hErr := sha256FileP401(resolved); hErr == nil {
			currentDiskHash = h
		}
		if info.Size() <= d.largeFileThresh {
			if raw, rErr := os.ReadFile(resolved); rErr == nil {
				currentDiskText = string(raw)
			}
		}
	}

	conflictReason := ""
	switch {
	case diskMissing:
		conflictReason = "file_missing"
	case fresh.ArtifactVersionChanged || expVer != fresh.LatestArtifactVersion:
		conflictReason = "stale_artifact_version"
	case fresh.DiskFileChanged || (expHash != "" && currentDiskHash != expHash):
		conflictReason = "file_mutated_since_open"
	}

	if conflictReason != "" {
		oldVsNew := fresh.OldVsNewDiff
		if oldVsNew == "" && (sess.OpenedContent != "" || currentDiskText != "") {
			oldVsNew = BuildUnifiedDiff(
				fmt.Sprintf("%s@opened-v%d", sess.FilePath, sess.ArtifactVersion),
				fmt.Sprintf("%s@current-disk", sess.FilePath),
				sess.OpenedContent,
				currentDiskText,
			)
		}
		curVsProposed := BuildUnifiedDiff(
			fmt.Sprintf("%s@current-disk", sess.FilePath),
			fmt.Sprintf("%s@stale-proposal", sess.FilePath),
			currentDiskText,
			req.ProposedContent,
		)

		cid := fmt.Sprintf("diff-conflict-%d", d.seq.Add(1))
		rec := &DiffWriteConflict{
			ConflictID:            cid,
			DiffSessionID:         sess.DiffSessionID,
			TaskID:                sess.TaskID,
			FilePath:              sess.FilePath,
			Reason:                conflictReason,
			OpenedArtifactVersion: sess.ArtifactVersion,
			LatestArtifactVersion: fresh.LatestArtifactVersion,
			OpenedSHA256:          sess.OpenedSHA256,
			CurrentSHA256:         currentDiskHash,
			OpenedContent:         sess.OpenedContent,
			CurrentDiskContent:    currentDiskText,
			ProposedContent:       req.ProposedContent,
			OldVsNewDiff:          oldVsNew,
			CurrentVsProposedDiff: curVsProposed,
			CreatedAt:             d.now().UTC(),
		}

		d.mu.Lock()
		d.conflicts[cid] = rec
		d.metrics.WriteBackConflicts++
		d.metrics.CurrentDraftsPreserved++
		d.recordTraceLocked("writeback_conflict", fmt.Sprintf("conflict=%s reason=%s file=%s", cid, conflictReason, sess.FilePath))
		d.mu.Unlock()
		d.pushDeliverablesDOM()

		return DiffWriteBackResult{
			Applied:               false,
			Status:                CollabStatusConflict,
			ConflictID:            cid,
			ConflictReason:        conflictReason,
			TaskID:                sess.TaskID,
			FilePath:              sess.FilePath,
			OpenedArtifactVersion: sess.ArtifactVersion,
			LatestArtifactVersion: fresh.LatestArtifactVersion,
			OpenedSHA256:          sess.OpenedSHA256,
			CurrentSHA256:         currentDiskHash,
			CurrentDraftPreserved: true,
			OldVsNewDiff:          oldVsNew,
			CurrentVsProposedDiff: curVsProposed,
			UserMessage:           "检测到文件继续变化或写回版本已过期：已保留当前现稿并生成新旧版本差异，未覆盖任何内容。",
			ResolutionOptions: []string{
				"keep_current_draft",
				"preview_old_vs_new_diff",
				"relocate_to_latest",
				"save_as_followup_requirement",
			},
		}, ErrDiffWriteConflict
	}

	// Fresh & verified: write atomically via temp file + rename in same directory.
	if err := writeFileAtomicP401(resolved, []byte(req.ProposedContent), 0o644); err != nil {
		return DiffWriteBackResult{
			Applied:               false,
			Status:                CollabStatusConflict,
			ConflictReason:        "write_failed",
			TaskID:                sess.TaskID,
			FilePath:              sess.FilePath,
			CurrentDraftPreserved: true,
			UserMessage:           fmt.Sprintf("写入失败：%v", err),
		}, err
	}
	newSum := sha256.Sum256([]byte(req.ProposedContent))
	newHash := hex.EncodeToString(newSum[:])

	d.mu.Lock()
	if liveSess, ok := d.diffSessions[sess.DiffSessionID]; ok && liveSess != nil {
		liveSess.OpenedSHA256 = newHash
		liveSess.OpenedSizeBytes = int64(len(req.ProposedContent))
		liveSess.OpenedContent = req.ProposedContent
	}
	if cached, ok := d.cacheByTask[sess.TaskID]; ok && cached != nil {
		for i := range cached.Files {
			if cached.Files[i].Path == sess.FilePath {
				cached.Files[i].SHA256 = newHash
				cached.Files[i].SizeBytes = int64(len(req.ProposedContent))
				break
			}
		}
	}
	d.metrics.WriteBackSaved++
	d.recordTraceLocked("writeback_saved", fmt.Sprintf("task=%s file=%s sha=%s", sess.TaskID, sess.FilePath, newHash[:minIntP401(12, len(newHash))]))
	d.mu.Unlock()
	d.pushDeliverablesDOM()

	return DiffWriteBackResult{
		Applied:               true,
		Status:                CollabStatusSaved,
		TaskID:                sess.TaskID,
		FilePath:              sess.FilePath,
		OpenedArtifactVersion: sess.ArtifactVersion,
		LatestArtifactVersion: fresh.LatestArtifactVersion,
		OpenedSHA256:          sess.OpenedSHA256,
		CurrentSHA256:         newHash,
		NewSHA256:             newHash,
		CurrentDraftPreserved: false,
		UserMessage:           "已核对版本与内容校验后完成受管写回。",
	}, nil
}

// RelocateDiffToLatest explicitly re-anchors an opened diff session to the current
// disk file and latest archived artifact version after reviewing an old-vs-new diff,
// while NEVER mutating any previously frozen DeliverableDiffRef (V4-01).
func (d *KanbanDeliverablesController) RelocateDiffToLatest(ctx context.Context, diffSessionID string) (*OpenDiffSession, error) {
	sess, ok := d.DiffSession(diffSessionID)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrDiffSessionNotFound, diffSessionID)
	}
	snap, err := d.OpenTaskDeliverables(ctx, sess.TaskID, 0, true)
	if err != nil {
		return nil, err
	}
	return d.OpenFileDiff(ctx, snap.TaskID, snap.Base.ArtifactVersion, sess.FilePath)
}

// LatestConflict returns the most recent unresolved write-back conflict for a diff session.
func (d *KanbanDeliverablesController) LatestConflict(diffSessionID string) (*DiffWriteConflict, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	var latest *DiffWriteConflict
	for _, c := range d.conflicts {
		if c.DiffSessionID == diffSessionID && !c.Resolved {
			if latest == nil || c.CreatedAt.After(latest.CreatedAt) {
				cp := *c
				latest = &cp
			}
		}
	}
	if latest == nil {
		return nil, false
	}
	return latest, true
}

func nonEmptyPaths(paths ...string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, filepath.Clean(t))
		}
	}
	return out
}

func resolvePathWithinRoots(candidate string, roots []string) (string, bool) {
	cand := strings.TrimSpace(candidate)
	if cand == "" || len(roots) == 0 {
		return "", false
	}
	absCand, err := filepath.Abs(filepath.Clean(cand))
	if err != nil {
		return "", false
	}
	evalCand := absCand
	if resolved, eErr := filepath.EvalSymlinks(absCand); eErr == nil {
		evalCand = resolved
	} else if parentResolved, pErr := filepath.EvalSymlinks(filepath.Dir(absCand)); pErr == nil {
		evalCand = filepath.Join(parentResolved, filepath.Base(absCand))
	}

	for _, root := range roots {
		absRoot, rErr := filepath.Abs(filepath.Clean(root))
		if rErr != nil {
			continue
		}
		evalRoot := absRoot
		if resolvedRoot, eErr := filepath.EvalSymlinks(absRoot); eErr == nil {
			evalRoot = resolvedRoot
		}
		if isPathInsideRootP401(evalCand, evalRoot) {
			return evalCand, true
		}
	}
	return "", false
}

func isPathInsideRootP401(target, root string) bool {
	if runtime.GOOS == "windows" {
		target = strings.ToLower(target)
		root = strings.ToLower(root)
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func pathCompareKeyP401(p string) string {
	clean := filepath.Clean(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

func sha256FileP401(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func isBinaryBytesP401(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return true
	}
	trimmed := data[:trimTrailingPartialUTF8(data)]
	return len(trimmed) > 0 && !utf8.Valid(trimmed)
}

func trimTrailingPartialUTF8(b []byte) int {
	n := len(b)
	for drop := 0; drop < 4 && drop < n; drop++ {
		if utf8.Valid(b[:n-drop]) {
			return n - drop
		}
	}
	return n
}

func writeFileAtomicP401(targetPath string, content []byte, perm os.FileMode) error {
	dir := filepath.Dir(targetPath)
	tmp, err := os.CreateTemp(dir, ".doro-p401-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmpName, perm)
	if err := os.Rename(tmpName, targetPath); err != nil {
		// On Windows, os.Rename may fail if target already exists on older FS layers;
		// fallback to direct write only after temp file succeeded.
		if wErr := os.WriteFile(targetPath, content, perm); wErr != nil {
			return err
		}
		_ = os.Remove(tmpName)
		cleanup = false
		return nil
	}
	cleanup = false
	return nil
}

var gitDiffHeaderRe = regexp.MustCompile(`^diff --git (?:"?a/([^"]+)"?|a/(\S+)) (?:"?b/([^"]+)"?|b/(\S+))$`)

func splitUnifiedDiffByFile(unified string, roots ...string) map[string]string {
	out := make(map[string]string)
	if strings.TrimSpace(unified) == "" {
		return out
	}
	normRoots := make([]string, 0, len(roots))
	for _, r := range roots {
		if trimmed := strings.TrimSpace(r); trimmed != "" {
			s := strings.TrimRight(filepath.ToSlash(filepath.Clean(trimmed)), "/")
			normRoots = append(normRoots, s)
			if eval, err := filepath.EvalSymlinks(trimmed); err == nil {
				es := strings.TrimRight(filepath.ToSlash(filepath.Clean(eval)), "/")
				if es != s {
					normRoots = append(normRoots, es)
				}
			}
		}
	}

	lines := splitDiffLines(unified)
	var curPath string
	var buf []string

	flush := func() {
		if curPath != "" && len(buf) > 0 {
			norm := stripRootsFromDiffPath(curPath, normRoots)
			if existing, ok := out[norm]; ok && existing != "" {
				out[norm] = existing + "\n" + strings.Join(buf, "\n")
			} else {
				out[norm] = strings.Join(buf, "\n")
			}
		}
		buf = nil
	}

	for i := 0; i < len(lines); i++ {
		ln := lines[i]
		if m := gitDiffHeaderRe.FindStringSubmatch(ln); len(m) == 5 {
			flush()
			oldP := normalizeDiffHeaderPath(firstNonEmptyKanban(m[1], m[2]))
			newP := normalizeDiffHeaderPath(firstNonEmptyKanban(m[3], m[4]))
			curPath = newP
			if curPath == "" || curPath == "/dev/null" {
				curPath = oldP
			}
			buf = append(buf, ln)
			continue
		}
		if strings.HasPrefix(ln, "diff --git a/") {
			flush()
			if idx := strings.LastIndex(ln, " b/"); idx > len("diff --git a/") {
				oldP := normalizeDiffHeaderPath(ln[len("diff --git "):idx])
				newP := normalizeDiffHeaderPath(ln[idx+1:])
				curPath = newP
				if curPath == "" || curPath == "/dev/null" {
					curPath = oldP
				}
			}
			buf = append(buf, ln)
			continue
		}
		if strings.HasPrefix(ln, "--- ") && i+1 < len(lines) && strings.HasPrefix(lines[i+1], "+++ ") &&
			(len(buf) == 0 || !strings.HasPrefix(buf[0], "diff --git ")) {
			flush()
			oldP := normalizeDiffHeaderPath(strings.TrimPrefix(ln, "--- "))
			newP := normalizeDiffHeaderPath(strings.TrimPrefix(lines[i+1], "+++ "))
			curPath = newP
			if curPath == "" || curPath == "/dev/null" {
				curPath = oldP
			}
			buf = append(buf, ln)
			continue
		}
		if curPath != "" {
			buf = append(buf, ln)
		}
	}
	flush()
	return out
}

func normalizeDiffHeaderPath(raw string) string {
	p := strings.TrimSpace(raw)
	if idx := strings.IndexByte(p, '\t'); idx >= 0 {
		p = p[:idx]
	}
	p = strings.Trim(p, `"`)
	// Unescape doubled backslashes emitted by git diff --no-index on Windows.
	p = strings.ReplaceAll(p, `\\`, `/`)
	p = strings.ReplaceAll(p, `\`, `/`)
	p = strings.TrimPrefix(p, "a/")
	p = strings.TrimPrefix(p, "b/")
	p = strings.TrimPrefix(p, "./")
	return filepath.ToSlash(p)
}

func stripRootsFromDiffPath(p string, normRoots []string) string {
	clean := normalizeDiffHeaderPath(p)
	for _, root := range normRoots {
		prefix := root + "/"
		if runtime.GOOS == "windows" {
			if len(clean) > len(prefix) && strings.EqualFold(clean[:len(prefix)], prefix) {
				return strings.TrimPrefix(clean[len(prefix):], "./")
			}
		} else {
			if strings.HasPrefix(clean, prefix) {
				return strings.TrimPrefix(clean[len(prefix):], "./")
			}
			if trimmed := strings.TrimPrefix(root, "/"); trimmed != root {
				relPrefix := trimmed + "/"
				if strings.HasPrefix(clean, relPrefix) {
					return strings.TrimPrefix(clean[len(relPrefix):], "./")
				}
			}
		}
	}
	return strings.TrimPrefix(clean, "./")
}

func lookupPerFileDiff(m map[string]string, normRel string) string {
	if diff, ok := m[normRel]; ok {
		return diff
	}
	for k, v := range m {
		if strings.EqualFold(k, normRel) {
			return v
		}
	}
	return ""
}

func countDiffLines(s string) int {
	if strings.TrimSpace(s) == "" {
		return 0
	}
	return len(splitDiffLines(s))
}

func truncateDiffLines(diff string, maxLines int) string {
	lines := splitDiffLines(diff)
	if len(lines) <= maxLines {
		return diff
	}
	return strings.Join(lines[:maxLines], "\n") + fmt.Sprintf("\n... (truncated: showing %d of %d lines)", maxLines, len(lines))
}

func sanitizeDiffIDPart(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "task"
	}
	if b.Len() > 20 {
		return b.String()[:20]
	}
	return b.String()
}

func minIntP401(a, b int) int {
	if a < b {
		return a
	}
	return b
}
