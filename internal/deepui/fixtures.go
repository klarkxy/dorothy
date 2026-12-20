package deepui

import (
	"time"

	"dorothy/internal/model"
)

// SharedFixtureSet provides deterministic, desensitized fixtures reusable by
// both Go native UI tests and WebView/Core integration tests (Issue #81 step 3).
// Zero secrets, zero live credentials, zero host paths.
type SharedFixtureSet struct {
	PlainText       PlainTextFixture       `json:"plain_text"`
	StaticCard      StaticCardFixture      `json:"static_card"`
	VersionedResult VersionedResultFixture `json:"versioned_result"`
	InvalidRef      InvalidRefFixture      `json:"invalid_ref"`
}

// PlainTextFixture verifies plain-text answers stay plain text with 0 cards.
type PlainTextFixture struct {
	Markdown string         `json:"markdown"`
	Blocks   []MessageBlock `json:"blocks"`
}

// StaticCardFixture represents a model-authored interactive static card
// (non-refreshable, ViewTrustModelStatic) with formula evaluation and controls.
type StaticCardFixture struct {
	SourceKey  model.GeneratedViewSourceKey      `json:"source_key"`
	Markdown   string                            `json:"markdown"`
	RawSource  string                            `json:"raw_source"`
	Layout     model.NormalizedViewLayout        `json:"layout"`
	Snapshot   model.GeneratedViewResultSnapshot `json:"snapshot"`
	ControlIDs []string                          `json:"control_ids"`
}

// VersionedResultFixture models the canonical "最近七天失败任务" scenario from
// generated-views.md §1 & §6 with two presentation revisions and two snapshots
// so renderers and storage can verify historical-vs-active isolation.
type VersionedResultFixture struct {
	SourceKey       model.GeneratedViewSourceKey      `json:"source_key"`
	DefinitionID    string                            `json:"definition_id"`
	BindingRequest  model.ViewBindingRequest          `json:"binding_request"`
	Rev1Source      string                            `json:"rev1_source"`
	Rev1Layout      model.NormalizedViewLayout        `json:"rev1_layout"`
	Rev2Source      string                            `json:"rev2_source"`
	Rev2Layout      model.NormalizedViewLayout        `json:"rev2_layout"`
	SnapshotV1      model.GeneratedViewResultSnapshot `json:"snapshot_v1"`
	SnapshotV2      model.GeneratedViewResultSnapshot `json:"snapshot_v2"`
	HistoricalRef   model.GeneratedViewSnapshotRef    `json:"historical_ref"`
	ActiveRefAfter  model.GeneratedViewSnapshotRef    `json:"active_ref_after"`
	FilteredTestIDs []string                          `json:"filtered_test_ids"`
}

// InvalidRefFixture collects locally-degraded error cases (unknown version,
// cycle, malformed input, forged execution binding) alongside readable trailing prose.
type InvalidRefFixture struct {
	UnknownVersionMarkdown string                            `json:"unknown_version_markdown"`
	UnknownVersionBlocks   []MessageBlock                    `json:"unknown_version_blocks"`
	CycleMarkdown          string                            `json:"cycle_markdown"`
	CycleBlocks            []MessageBlock                    `json:"cycle_blocks"`
	MalformedMarkdown      string                            `json:"malformed_markdown"`
	MalformedBlocks        []MessageBlock                    `json:"malformed_blocks"`
	ForgedBindingRequest   model.ViewBindingRequest          `json:"forged_binding_request"`
	ForgedBindingResult    model.ViewBindingResult           `json:"forged_binding_result"`
	RevokedSnapshot        model.GeneratedViewResultSnapshot `json:"revoked_snapshot"`
}

// BuildSharedFixtures returns a fresh deterministic, desensitized SharedFixtureSet.
func BuildSharedFixtures() SharedFixtureSet {
	baseTime := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	windowStart := baseTime.AddDate(0, 0, -7)
	windowEnd := baseTime

	// 1. Plain text fixture.
	plainMD := "最近七天内没有发现异常任务，无需展开卡片。"
	plainBlocks := ExtractMessageBlocks(plainMD, ProjectOptions{})

	// 2. Static interactive card fixture (model_static, not refreshable).
	staticSrc := `title = "构建耗时估算"
root = Stack([mode_tabs, workers, tier, est_metric, breakdown])
mode_tabs = Tabs("视图", [tab_est, tab_note])
tab_est = Stack([Text("按并发数估算总耗时")], {label: "估算"})
tab_note = Stack([Text("静态估算仅用于参考，不连接真实任务库")], {label: "说明"})
workers = Slider("并发数", 1, 8, 2, 1, "路")
tier = Choice("测试档位", [Option("快速", "fast"), Option("完整", "full")], "fast")
base_min = tier == "full" ? 24 : 12
est_min = round(base_min / workers, 1)
est_metric = Metric("预计耗时", est_min, "分钟")
breakdown = Table([Col("stage", "阶段"), Col("minutes", "耗时")], [["编译", 4], ["单测", est_min]], "阶段拆分", {sortable: true})`

	staticMD := "以下为模型给出的静态估算卡：\n\n```deepui\n" + staticSrc + "\n```\n\n如需真实耗时，请执行受管只读查询。"
	staticSourceKey := model.GeneratedViewSourceKey{
		WorkspaceID: "ws-alpha",
		SegmentID:   "seg-main-01",
		MessageID:   "msg-static-01",
		BlockID:     "dv-0",
	}
	staticLayout := Project(staticSrc, ProjectOptions{})
	staticSnap := model.GeneratedViewResultSnapshot{
		SnapshotID:                "fixture-snap-static-1",
		DefinitionID:              "fixture-def-static-1",
		CompatiblePresentationRev: 1,
		SourceKey:                 staticSourceKey,
		TrustLevel:                model.ViewTrustModelStatic,
		Status:                    model.SnapshotStatusStatic,
		ObservedAt:                baseTime,
		Coverage:                  model.SnapshotCoverage{Status: model.CoverageUnknown, WorkspaceID: "ws-alpha"},
		SummaryMetrics: map[string]model.ProjectedValue{
			"est_min": model.ProjectedNumber(6, "6"),
		},
		CreatedAt: baseTime,
	}

	// 3. Versioned verified result fixture ("最近七天失败任务": 2 test_failure + 1 unknown = 3 rows).
	verSourceKey := model.GeneratedViewSourceKey{
		WorkspaceID: "ws-alpha",
		SegmentID:   "seg-main-01",
		MessageID:   "msg-tasks-01",
		BlockID:     "dv-0",
	}
	rowRefs := map[int]model.GeneratedViewObjectRef{
		0: {ObjectKind: "task", ObjectID: "task-101", WorkspaceID: "ws-alpha", ObjectVersion: 4, AttemptID: "att-101-3", AttemptNo: 3},
		1: {ObjectKind: "task", ObjectID: "task-102", WorkspaceID: "ws-alpha", ObjectVersion: 2, AttemptID: "att-102-1", AttemptNo: 1},
		2: {ObjectKind: "task", ObjectID: "task-103", WorkspaceID: "ws-alpha", ObjectVersion: 1, AttemptID: "att-103-1", AttemptNo: 1},
	}
	rev1Src := `title = "最近七天失败任务"
root = Stack([reason_filter, total_metric, failed_table])
reason_filter = Choice("失败原因", [Option("全部", "all"), Option("测试失败", "测试失败"), Option("未知", "未知")], "all")
total_metric = Metric("窗口内失败", 3, "项")
failed_table = Table([Col("task_id", "任务"), Col("reason", "原因"), Col("failed_at", "最近失败时间")], [["task-101", "测试失败", "2026-12-19 10:00"], ["task-102", "测试失败", "2026-12-18 14:30"], ["task-103", null, "2026-12-17 09:15"]], "按原因分组", {sortable: true})`

	rev2Src := `title = "最近七天失败任务（按最近失败排序）"
root = Stack([reason_filter, total_metric, failed_table])
reason_filter = Choice("失败原因", [Option("全部", "all"), Option("测试失败", "测试失败"), Option("未知", "未知")], "all")
total_metric = Metric("窗口内失败", 3, "项")
failed_table = Table([Col("failed_at", "最近失败时间"), Col("task_id", "任务"), Col("reason", "原因")], [["2026-12-19 10:00", "task-101", "测试失败"], ["2026-12-18 14:30", "task-102", "测试失败"], ["2026-12-17 09:15", "task-103", null]], "按最近一次失败倒序", {sortable: true})`

	rev1Layout := Project(rev1Src, ProjectOptions{
		RowObjectRefs: rowRefs,
		FieldMappings: []model.FieldMapping{
			{SlotID: "failed_table", ColumnKey: "task_id", SourceField: "id", Label: "任务"},
			{SlotID: "failed_table", ColumnKey: "reason", SourceField: "failure_reason", Label: "原因"},
			{SlotID: "failed_table", ColumnKey: "failed_at", SourceField: "last_failed_at", Label: "最近失败时间"},
		},
	})
	rev2Layout := Project(rev2Src, ProjectOptions{
		RowObjectRefs: rowRefs,
		FieldMappings: []model.FieldMapping{
			{SlotID: "failed_table", ColumnKey: "failed_at", SourceField: "last_failed_at", Label: "最近失败时间"},
			{SlotID: "failed_table", ColumnKey: "task_id", SourceField: "id", Label: "任务"},
			{SlotID: "failed_table", ColumnKey: "reason", SourceField: "failure_reason", Label: "原因"},
		},
	})

	bindingReq := model.ViewBindingRequest{
		SourceExecutionID: "run-tasks-20261220-01",
		ResultStepID:      "step-list-failed",
		AllowedFields:     []string{"id", "failure_reason", "last_failed_at"},
		WorkspaceID:       "ws-alpha",
		SegmentID:         "seg-main-01",
		TurnID:            "turn-01",
		BlockID:           "dv-0",
		BlockIndex:        0,
		CallerKind:        model.CallerSegmentAttempt,
		CallerID:          "dot-main",
	}

	snapV1 := model.GeneratedViewResultSnapshot{
		SnapshotID:                "fixture-snap-v1",
		DefinitionID:              "fixture-def-tasks-1",
		CompatiblePresentationRev: 1,
		SourceKey:                 verSourceKey,
		TrustLevel:                model.ViewTrustHostVerified,
		Status:                    model.SnapshotStatusVerified,
		SourceExecutionID:         bindingReq.SourceExecutionID,
		Binding: &model.SnapshotBindingSpec{
			ActionName:        model.ActionTaskList,
			SourceExecutionID: bindingReq.SourceExecutionID,
			ResultStepID:      bindingReq.ResultStepID,
			AllowedFields:     []string{"id", "failure_reason", "last_failed_at"},
			Refreshable:       true,
		},
		Objects:    []model.GeneratedViewObjectRef{rowRefs[0], rowRefs[1], rowRefs[2]},
		ObservedAt: baseTime,
		Coverage: model.SnapshotCoverage{
			Status:         model.CoverageComplete,
			WorkspaceID:    "ws-alpha",
			WindowLabel:    "last_7_days",
			WindowStart:    &windowStart,
			WindowEnd:      &windowEnd,
			ScannedRecords: 4,
			MatchedRecords: 3,
			TotalKnown:     4,
			UnknownCount:   1,
			PagesRead:      1,
		},
		ApprovedFields: []string{"id", "failure_reason", "last_failed_at"},
		ProjectedRows: []map[string]model.ProjectedValue{
			{"id": model.ProjectedString("task-101"), "failure_reason": model.ProjectedString("测试失败"), "last_failed_at": model.ProjectedString("2026-12-19 10:00")},
			{"id": model.ProjectedString("task-102"), "failure_reason": model.ProjectedString("测试失败"), "last_failed_at": model.ProjectedString("2026-12-18 14:30")},
			{"id": model.ProjectedString("task-103"), "failure_reason": model.ProjectedNull(), "last_failed_at": model.ProjectedString("2026-12-17 09:15")},
		},
		SummaryMetrics: map[string]model.ProjectedValue{
			"failed_count": model.ProjectedNumber(3, "3"),
		},
		CreatedAt: baseTime,
	}

	day2 := baseTime.Add(24 * time.Hour)
	day2Start := day2.AddDate(0, 0, -7)
	snapV2 := model.GeneratedViewResultSnapshot{
		SnapshotID:                "fixture-snap-v2",
		DefinitionID:              "fixture-def-tasks-1",
		CompatiblePresentationRev: 2,
		SourceKey:                 verSourceKey,
		TrustLevel:                model.ViewTrustHostVerified,
		Status:                    model.SnapshotStatusVerified,
		SourceExecutionID:         "run-tasks-20261221-01",
		Binding: &model.SnapshotBindingSpec{
			ActionName:        model.ActionTaskList,
			SourceExecutionID: "run-tasks-20261221-01",
			ResultStepID:      "step-list-failed",
			AllowedFields:     []string{"id", "failure_reason", "last_failed_at"},
			Refreshable:       true,
		},
		Objects:    []model.GeneratedViewObjectRef{rowRefs[0], rowRefs[1]},
		ObservedAt: day2,
		Coverage: model.SnapshotCoverage{
			Status:         model.CoverageComplete,
			WorkspaceID:    "ws-alpha",
			WindowLabel:    "last_7_days",
			WindowStart:    &day2Start,
			WindowEnd:      &day2,
			ScannedRecords: 3,
			MatchedRecords: 2,
			TotalKnown:     3,
			UnknownCount:   0,
			PagesRead:      1,
		},
		ApprovedFields: []string{"id", "failure_reason", "last_failed_at"},
		ProjectedRows: []map[string]model.ProjectedValue{
			{"id": model.ProjectedString("task-101"), "failure_reason": model.ProjectedString("测试失败"), "last_failed_at": model.ProjectedString("2026-12-19 10:00")},
			{"id": model.ProjectedString("task-102"), "failure_reason": model.ProjectedString("测试失败"), "last_failed_at": model.ProjectedString("2026-12-18 14:30")},
		},
		SummaryMetrics: map[string]model.ProjectedValue{
			"failed_count": model.ProjectedNumber(2, "2"),
		},
		CreatedAt: day2,
	}

	// 4. Invalid / degraded reference fixture.
	unknownVerMD := "前导说明。\n\n```deepui v99\nroot = Text(\"future\")\n```\n\n后续正文依然可读。"
	cycleMD := "循环测试：\n\n```deepui\nroot = Stack([a])\na = Stack([b])\nb = Stack([a])\n```\n\n循环降级后正文依然可读。"
	malformedMD := "畸形输入：\n\n```deepui\nroot = Table([Col(\"k\", \"键\")], [[1e]])\n```\n\n畸形块降级后正文依然可读。"
	forgedReq := model.ViewBindingRequest{
		SourceExecutionID: "forged-exec-99999",
		ResultStepID:      "step-fake",
		AllowedFields:     []string{"id"},
		WorkspaceID:       "ws-alpha",
		SegmentID:         "seg-main-01",
		TurnID:            "turn-02",
		BlockID:           "dv-0",
		CallerKind:        model.CallerSegmentAttempt,
		CallerID:          "dot-main",
	}
	forgedRes := model.EvaluateViewBinding(forgedReq, nil, baseTime)
	revokedSnap := model.GeneratedViewResultSnapshot{
		SnapshotID:                "fixture-snap-revoked",
		DefinitionID:              "fixture-def-revoked",
		CompatiblePresentationRev: 1,
		SourceKey: model.GeneratedViewSourceKey{
			WorkspaceID: "ws-alpha",
			SegmentID:   "seg-sealed-00",
			MessageID:   "msg-revoked-01",
			BlockID:     "dv-0",
		},
		TrustLevel:    model.ViewTrustDegraded,
		Status:        model.SnapshotStatusRevoked,
		ObservedAt:    baseTime,
		Coverage:      model.SnapshotCoverage{Status: model.CoverageUnknown, WorkspaceID: "ws-alpha"},
		DegradeReason: "permission_revoked",
		CreatedAt:     baseTime,
	}

	return SharedFixtureSet{
		PlainText: PlainTextFixture{
			Markdown: plainMD,
			Blocks:   plainBlocks,
		},
		StaticCard: StaticCardFixture{
			SourceKey:  staticSourceKey,
			Markdown:   staticMD,
			RawSource:  staticSrc,
			Layout:     staticLayout,
			Snapshot:   staticSnap,
			ControlIDs: []string{"mode_tabs", "workers", "tier", "breakdown"},
		},
		VersionedResult: VersionedResultFixture{
			SourceKey:       verSourceKey,
			DefinitionID:    "fixture-def-tasks-1",
			BindingRequest:  bindingReq,
			Rev1Source:      rev1Src,
			Rev1Layout:      rev1Layout,
			Rev2Source:      rev2Src,
			Rev2Layout:      rev2Layout,
			SnapshotV1:      snapV1,
			SnapshotV2:      snapV2,
			HistoricalRef:   snapV1.SnapshotRef(1),
			ActiveRefAfter:  snapV2.SnapshotRef(2),
			FilteredTestIDs: []string{"task-101", "task-102"},
		},
		InvalidRef: InvalidRefFixture{
			UnknownVersionMarkdown: unknownVerMD,
			UnknownVersionBlocks:   ExtractMessageBlocks(unknownVerMD, ProjectOptions{}),
			CycleMarkdown:          cycleMD,
			CycleBlocks:            ExtractMessageBlocks(cycleMD, ProjectOptions{}),
			MalformedMarkdown:      malformedMD,
			MalformedBlocks:        ExtractMessageBlocks(malformedMD, ProjectOptions{}),
			ForgedBindingRequest:   forgedReq,
			ForgedBindingResult:    forgedRes,
			RevokedSnapshot:        revokedSnap,
		},
	}
}
