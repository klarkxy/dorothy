package deepui

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"dorothy/internal/model"
)

func TestGV01_RestrictedProjectionControlsAndConstraints(t *testing.T) {
	src := lines(
		`title = "任务控制台"`,
		`root = Stack([view_tabs, workers, tier, enabled, note, summary, task_tbl, InlineChoice])`,
		`view_tabs = Tabs("页签", [p1, p2])`,
		`p1 = Stack([Text("概览：比率 < a 且 x > 1")], {label: "概览"})`,
		`p2 = Stack([Text("详情")], {label: "详情"})`,
		`workers = Slider("并发", 1, 8, 2, 1, "路")`,
		`tier = Choice("档位", [Option("快速", "fast"), Option("完整", "full")], "fast")`,
		`enabled = Toggle("仅看失败", true)`,
		`note = Input("备注", "输入筛选词", "test", {maxLength: 32})`,
		`score = workers * 10`,
		`summary = Metric("估算分", score, "分")`,
		`task_tbl = Table([Col("id", "任务"), Col("reason", "原因")], [["t1", "测试失败"], ["t2", null]], "任务表", {sortable: true})`,
		`InlineChoice = Stack([Choice("匿名选择", ["A", "B"], "A")])`,
	)

	layout := Project(src, ProjectOptions{})
	if layout.Degraded || layout.Root == nil {
		t.Fatalf("expected clean projection, got degraded=%v reasons=%v", layout.Degraded, layout.DegradeReasons)
	}
	if layout.SchemaVersion != model.GeneratedViewSchemaVersion {
		t.Fatalf("schema version = %d, want %d", layout.SchemaVersion, model.GeneratedViewSchemaVersion)
	}

	byID := map[string]model.ControlDescriptor{}
	anonCount := 0
	for _, ctrl := range layout.Controls {
		if ctrl.Stable {
			byID[ctrl.ControlID] = ctrl
		} else {
			anonCount++
			if !strings.HasPrefix(ctrl.EphemeralID, "anon/") {
				t.Errorf("anonymous control missing ephemeral id: %+v", ctrl)
			}
		}
	}
	if anonCount != 1 {
		t.Fatalf("expected exactly 1 anonymous control (inline Choice), got %d (%+v)", anonCount, layout.Controls)
	}
	for _, wantID := range []string{"view_tabs", "workers", "tier", "enabled", "note", "task_tbl"} {
		if _, ok := byID[wantID]; !ok {
			t.Errorf("missing stable control %q in %+v", wantID, byID)
		}
	}
	if byID["workers"].Constraint.Min == nil || *byID["workers"].Constraint.Min != 1 || *byID["workers"].Constraint.Max != 8 {
		t.Errorf("unexpected slider bounds: %+v", byID["workers"].Constraint)
	}
	if byID["note"].Constraint.MaxLength != 32 {
		t.Errorf("expected input maxLength 32, got %d", byID["note"].Constraint.MaxLength)
	}
	if len(byID["tier"].Constraint.AllowedValues) != 2 {
		t.Errorf("expected 2 choice allowed values, got %+v", byID["tier"].Constraint.AllowedValues)
	}

	// Verify EnvOverride recomputes formulas identically on Go side.
	updated := Project(src, ProjectOptions{
		EnvOverride: map[string]Value{"workers": NumberValue(5)},
	})
	if updated.Degraded || updated.Root == nil {
		t.Fatalf("override projection failed: %v", updated.DegradeReasons)
	}
	metricNode := updated.Root.Children[5]
	if metricNode.Value == nil || metricNode.Value.Num == nil || *metricNode.Value.Num != 50 {
		t.Fatalf("expected metric score=50 with workers=5, got %+v", metricNode.Value)
	}

	// Verify null table cell marks Unknown=true instead of faking 0.
	tblNode := updated.Root.Children[6]
	if !tblNode.Rows[1].Cells[1].Unknown {
		t.Fatalf("expected null cell to set Unknown=true, got %+v", tblNode.Rows[1].Cells[1])
	}
}

func TestGV01_SecurityRejectsHTMLIPCCommandsAndResourcePaths(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{"image local path", `root = Image("C:\\secret.png", "leak")`},
		{"image external url", `root = Image("https://evil.example/x.png", "ext")`},
		{"sources external url", `root = Sources([Source("doc", "https://evil.example/doc")])`},
		{"raw script tag", `root = Text("<script>alert(1)</script>")`},
		{"raw img onerror", `root = Text("<img src=x onerror=alert(1)>")`},
		{"raw iframe tag", `root = Callout("<iframe src=evil></iframe>", "warn")`},
		{"inline event attr", `root = Text("click onclick=steal()")`},
		{"ipc uri scheme", `root = Text("ipc://core/exec")`},
		{"doro uri scheme", `root = Text("doro://task/delete")`},
		{"webview bridge", `root = Text("window.chrome.webview.postMessage(1)")`},
		{"shell command sh -c", `root = Text("sh -c whoami")`},
		{"shell command cmd /c", `root = Text("cmd /c dir")`},
		{"file scheme", `root = Text("file:///etc/passwd")`},
		{"windows abs path", `root = Text("C:\\Users\\admin\\secret.txt")`},
		{"unc path", `root = Text("\\\\server\\share\\file")`},
		{"unix system path", `root = Text("/etc/passwd")`},
		{"path traversal", `root = Text("../../.env")`},
		{"external https url in text", `root = Text("https://attacker.invalid/collect")`},
		{"unknown html prop", `root = Text("ok", {html: "<b>raw</b>"})`},
		{"unknown ipc prop", `root = Submit("Run", {ipc: "task.cancel"})`},
		{"math raw unmodeled", `root = Math({mathPoints: [{id: "p", x: 1, y: 2}]})`},
		{"map raw unmodeled", `root = Map({locations: [{label: "a", lat: 0, lng: 0}]})`},
		{"multi choice list xss", `root = Choice("pick", ["a"], ["<script>x</script>"], {multi: true})`},
	}
	for _, tc := range cases {
		layout := Project(tc.src, ProjectOptions{})
		if !layout.Degraded || layout.Root != nil {
			t.Errorf("%s: expected local degradation, got degraded=%v root=%+v", tc.name, layout.Degraded, layout.Root)
		}
	}

	// Secret redaction in summary.
	redacted := RedactSummary("ok Bearer secretToken123456 DOROTHY_OWNER_TOKEN=tok123 sk-1234567890abcdef", 200)
	for _, leak := range []string{"secretToken123456", "tok123", "sk-1234567890abcdef"} {
		if strings.Contains(redacted, leak) {
			t.Errorf("summary leaked secret %q: %q", leak, redacted)
		}
	}
}

func TestGV01_2_BoundsExactBoundaryAndPlusOneDegradation(t *testing.T) {
	// 1. Source bytes: N passes, N+1 degrades.
	exactSrc := `root = Text("hello")`
	if l := Project(exactSrc, ProjectOptions{Limits: Limits{MaxSourceBytes: len(exactSrc)}}); l.Degraded {
		t.Fatalf("MaxSourceBytes exact N failed: %v", l.DegradeReasons)
	}
	if l := Project(exactSrc, ProjectOptions{Limits: Limits{MaxSourceBytes: len(exactSrc) - 1}}); !l.Degraded {
		t.Fatal("MaxSourceBytes N+1 must degrade")
	}

	// 2. Statements: N=3 passes, N+1=4 degrades.
	threeStmts := lines(`root = Stack([a, b])`, `a = Text("A")`, `b = Text("B")`)
	fourStmts := lines(`root = Stack([a, b, c])`, `a = Text("A")`, `b = Text("B")`, `c = Text("C")`)
	if l := Project(threeStmts, ProjectOptions{Limits: Limits{MaxStatements: 3}}); l.Degraded {
		t.Fatalf("MaxStatements exact N failed: %v", l.DegradeReasons)
	}
	if l := Project(fourStmts, ProjectOptions{Limits: Limits{MaxStatements: 3}}); !l.Degraded {
		t.Fatal("MaxStatements N+1 must degrade")
	}

	// 3. Tree depth: N=4 passes, N+1=5 degrades.
	buildDepth := func(d int) string {
		var rows []string
		for i := 0; i < d-1; i++ {
			name := fmt.Sprintf("n%d", i)
			if i == 0 {
				name = "root"
			}
			rows = append(rows, fmt.Sprintf("%s = Stack([n%d])", name, i+1))
		}
		rows = append(rows, fmt.Sprintf("n%d = Text(\"leaf\")", d-1))
		return lines(rows...)
	}
	if l := Project(buildDepth(4), ProjectOptions{Limits: Limits{MaxTreeDepth: 4}}); l.Degraded {
		t.Fatalf("MaxTreeDepth exact N failed: %v", l.DegradeReasons)
	}
	if l := Project(buildDepth(5), ProjectOptions{Limits: Limits{MaxTreeDepth: 4}}); !l.Degraded {
		t.Fatal("MaxTreeDepth N+1 must degrade")
	}

	// 4. Node count: N=4 (1 Stack + 3 Text) passes, N+1=5 (1 Stack + 4 Text) degrades.
	if l := Project(lines(`root = Stack([a, b, c])`, `a = Text("1")`, `b = Text("2")`, `c = Text("3")`), ProjectOptions{Limits: Limits{MaxNodeCount: 4}}); l.Degraded {
		t.Fatalf("MaxNodeCount exact N failed: %v", l.DegradeReasons)
	}
	if l := Project(lines(`root = Stack([a, b, c, d])`, `a = Text("1")`, `b = Text("2")`, `c = Text("3")`, `d = Text("4")`), ProjectOptions{Limits: Limits{MaxNodeCount: 4}}); !l.Degraded {
		t.Fatal("MaxNodeCount N+1 must degrade")
	}

	// 5. Table columns: N=3 passes, N+1=4 degrades.
	tblCols := func(cols int) string {
		cs := make([]string, cols)
		vs := make([]string, cols)
		for i := 0; i < cols; i++ {
			cs[i] = fmt.Sprintf(`Col("c%d", "C%d")`, i, i)
			vs[i] = fmt.Sprintf(`"v%d"`, i)
		}
		return fmt.Sprintf(`root = Table([%s], [[%s]])`, strings.Join(cs, ", "), strings.Join(vs, ", "))
	}
	if l := Project(tblCols(3), ProjectOptions{Limits: Limits{MaxTableColumns: 3}}); l.Degraded {
		t.Fatalf("MaxTableColumns exact N failed: %v", l.DegradeReasons)
	}
	if l := Project(tblCols(4), ProjectOptions{Limits: Limits{MaxTableColumns: 3}}); !l.Degraded {
		t.Fatal("MaxTableColumns N+1 must degrade")
	}

	// 6. Table rows: N=3 passes, N+1=4 degrades.
	tblRows := func(rows int) string {
		rs := make([]string, rows)
		for i := 0; i < rows; i++ {
			rs[i] = fmt.Sprintf(`["r%d", %d]`, i, i)
		}
		return fmt.Sprintf(`root = Table([Col("k", "K"), Col("v", "V")], [%s])`, strings.Join(rs, ", "))
	}
	if l := Project(tblRows(3), ProjectOptions{Limits: Limits{MaxTableRows: 3}}); l.Degraded {
		t.Fatalf("MaxTableRows exact N failed: %v", l.DegradeReasons)
	}
	if l := Project(tblRows(4), ProjectOptions{Limits: Limits{MaxTableRows: 3}}); !l.Degraded {
		t.Fatal("MaxTableRows N+1 must degrade")
	}

	// 7. Table cells: N=6 (3x2) passes, N+1=8 (4x2) degrades with MaxTableCells=6.
	if l := Project(tblRows(3), ProjectOptions{Limits: Limits{MaxTableCells: 6}}); l.Degraded {
		t.Fatalf("MaxTableCells exact N failed: %v", l.DegradeReasons)
	}
	if l := Project(tblRows(4), ProjectOptions{Limits: Limits{MaxTableCells: 6}}); !l.Degraded {
		t.Fatal("MaxTableCells N+1 must degrade")
	}

	// 8. Formula eval steps: exact N passes, N+1 degrades.
	// `1 + 2` takes 3 AST steps: Bin(+), Num(1), Num(2).
	if v, steps, err := EvalWithLimits("1 + 2", Env{}, 3); err != nil || v.Num != 3 || steps != 3 {
		t.Fatalf("EvalWithLimits exact N failed: v=%v steps=%d err=%v", v, steps, err)
	}
	if _, _, err := EvalWithLimits("1 + 2", Env{}, 2); err == nil {
		t.Fatal("EvalWithLimits N+1 must fail")
	}
	formulaCard := lines(`root = Metric("总计", 1 + 2)`)
	if l := Project(formulaCard, ProjectOptions{Limits: Limits{MaxFormulaEvalSteps: 3}}); l.Degraded {
		t.Fatalf("MaxFormulaEvalSteps exact N failed: %v", l.DegradeReasons)
	}
	if l := Project(formulaCard, ProjectOptions{Limits: Limits{MaxFormulaEvalSteps: 2}}); !l.Degraded {
		t.Fatal("MaxFormulaEvalSteps N+1 must degrade")
	}

	// 9. Formula count: N=2 passes, N+1=3 degrades.
	twoFormulas := lines(`root = Stack([x, m1, m2])`, `x = Number("x", 2)`, `m1 = Metric("a", x + 1)`, `m2 = Metric("b", x + 2)`)
	threeFormulas := lines(`root = Stack([x, m1, m2, m3])`, `x = Number("x", 2)`, `m1 = Metric("a", x + 1)`, `m2 = Metric("b", x + 2)`, `m3 = Metric("c", x + 3)`)
	if l := Project(twoFormulas, ProjectOptions{Limits: Limits{MaxFormulaCount: 2}}); l.Degraded {
		t.Fatalf("MaxFormulaCount exact N failed: %v", l.DegradeReasons)
	}
	if l := Project(threeFormulas, ProjectOptions{Limits: Limits{MaxFormulaCount: 2}}); !l.Degraded {
		t.Fatal("MaxFormulaCount N+1 must degrade")
	}

	// 10. Options per control: N=3 passes, N+1=4 degrades.
	if l := Project(`root = Choice("选择", ["a", "b", "c"], "a")`, ProjectOptions{Limits: Limits{MaxOptionsPerControl: 3}}); l.Degraded {
		t.Fatalf("MaxOptionsPerControl exact N failed: %v", l.DegradeReasons)
	}
	if l := Project(`root = Choice("选择", ["a", "b", "c", "d"], "a")`, ProjectOptions{Limits: Limits{MaxOptionsPerControl: 3}}); !l.Degraded {
		t.Fatal("MaxOptionsPerControl N+1 must degrade")
	}

	// 11. String bytes: N=5 passes, N+1=6 degrades.
	if l := Project(`root = Text("12345")`, ProjectOptions{Limits: Limits{MaxStringBytes: 5}}); l.Degraded {
		t.Fatalf("MaxStringBytes exact N failed: %v", l.DegradeReasons)
	}
	if l := Project(`root = Text("123456")`, ProjectOptions{Limits: Limits{MaxStringBytes: 5}}); !l.Degraded {
		t.Fatal("MaxStringBytes N+1 must degrade")
	}
}

func TestGV01_2_LocalDegradationPreservesTrailingProseAndSiblingCards(t *testing.T) {
	cases := []struct {
		name      string
		markdown  string
		wantTrail string
	}{
		{
			name:      "unknown schema version",
			markdown:  "前导正文。\n\n```deepui v99\nroot = Text(\"future\")\n```\n\n版本降级后的后续正文。",
			wantTrail: "版本降级后的后续正文。",
		},
		{
			name:      "component cycle",
			markdown:  "前导正文。\n\n```deepui\nroot = Stack([a])\na = Stack([b])\nb = Stack([a])\n```\n\n循环降级后的后续正文。",
			wantTrail: "循环降级后的后续正文。",
		},
		{
			name:      "formula let cycle",
			markdown:  "前导正文。\n\n```deepui\nroot = Metric(\"M\", a)\na = b + 1\nb = a + 1\n```\n\n公式循环后的后续正文。",
			wantTrail: "公式循环后的后续正文。",
		},
		{
			name:      "malformed input",
			markdown:  "前导正文。\n\n```deepui\nroot = Table([Col(\"k\", \"K\")], [[1e]])\n```\n\n畸形输入后的后续正文。",
			wantTrail: "畸形输入后的后续正文。",
		},
		{
			name:      "limit plus one",
			markdown:  "前导正文。\n\n```deepui\nroot = Table([Col(\"k\", \"K\")], [[\"1\"], [\"2\"], [\"3\"], [\"4\"]])\n```\n\n超限降级后的后续正文。",
			wantTrail: "超限降级后的后续正文。",
		},
	}

	opts := ProjectOptions{Limits: Limits{MaxTableRows: 3}}
	for _, tc := range cases {
		blocks := ExtractMessageBlocks(tc.markdown, opts)
		if len(blocks) != 3 {
			t.Fatalf("%s: expected 3 blocks (prose, degraded card, trailing prose), got %d: %+v", tc.name, len(blocks), blocks)
		}
		if blocks[0].Kind != MessageBlockText {
			t.Errorf("%s: block 0 should be text", tc.name)
		}
		if blocks[1].Kind != MessageBlockDeepUI || blocks[1].Layout == nil || !blocks[1].Layout.Degraded {
			t.Errorf("%s: block 1 should be degraded deepui, got %+v", tc.name, blocks[1])
		}
		if blocks[2].Kind != MessageBlockText || !strings.Contains(blocks[2].Text, tc.wantTrail) {
			t.Errorf("%s: trailing prose lost or corrupted: %+v", tc.name, blocks[2])
		}
	}

	// Same message with two cards having the SAME title must yield distinct BlockIDs.
	dualMD := "说明。\n\n```deepui\ntitle = \"同名卡\"\nroot = Metric(\"A\", 1)\n```\n\n中间正文。\n\n```deepui\ntitle = \"同名卡\"\nroot = Metric(\"B\", 2)\n```\n\n结尾正文。"
	blocks := ExtractMessageBlocks(dualMD, ProjectOptions{})
	var cards []MessageBlock
	for _, b := range blocks {
		if b.Kind == MessageBlockDeepUI {
			cards = append(cards, b)
		}
	}
	if len(cards) != 2 {
		t.Fatalf("expected 2 deepui cards, got %d", len(cards))
	}
	if cards[0].BlockID == cards[1].BlockID || cards[0].BlockID != "dv-0" || cards[1].BlockID != "dv-1" {
		t.Fatalf("expected distinct dv-0/dv-1 block IDs, got %q and %q", cards[0].BlockID, cards[1].BlockID)
	}
	if cards[0].Layout.Degraded || cards[1].Layout.Degraded {
		t.Fatalf("both dual cards should project cleanly")
	}
}

func TestGV01_SharedFixturesAndLocalTableFilterSort(t *testing.T) {
	fx := BuildSharedFixtures()

	// Cross-renderer JSON round-trip check & desensitization check.
	raw, err := json.Marshal(fx)
	if err != nil {
		t.Fatalf("marshal shared fixtures: %v", err)
	}
	var roundTrip SharedFixtureSet
	if err := json.Unmarshal(raw, &roundTrip); err != nil {
		t.Fatalf("unmarshal shared fixtures: %v", err)
	}
	serialized := string(raw)
	for _, secretPattern := range []string{"Bearer ", "DOROTHY_OWNER_TOKEN", "ghp_", "C:\\"} {
		if strings.Contains(serialized, secretPattern) {
			t.Errorf("shared fixtures must be desensitized, found %q", secretPattern)
		}
	}
	if reSecretPrefix.MatchString(serialized) || reSecretBearer.MatchString(serialized) || reSecretKeyPair.MatchString(serialized) {
		t.Errorf("shared fixtures matched secret redaction regex")
	}

	// 1. PlainText has 1 text block, 0 deepui cards.
	if len(fx.PlainText.Blocks) != 1 || fx.PlainText.Blocks[0].Kind != MessageBlockText {
		t.Fatalf("unexpected plain text blocks: %+v", fx.PlainText.Blocks)
	}

	// 2. StaticCard is model_static, not verified, not refreshable.
	if fx.StaticCard.Layout.Degraded || fx.StaticCard.Snapshot.IsVerified() || fx.StaticCard.Snapshot.IsRefreshable() {
		t.Fatalf("static fixture must be non-degraded static and non-refreshable: %+v", fx.StaticCard.Snapshot)
	}

	// 3. VersionedResult: 3 rows total, filtering "测试失败" leaves 2 rows, unknown cell stays unknown.
	if fx.VersionedResult.Rev1Layout.Degraded || fx.VersionedResult.Rev2Layout.Degraded {
		t.Fatalf("versioned fixture layouts should project cleanly")
	}
	if !fx.VersionedResult.SnapshotV1.IsVerified() || !fx.VersionedResult.SnapshotV1.IsRefreshable() {
		t.Fatalf("versioned snapshot v1 must be verified and refreshable")
	}
	if err := fx.VersionedResult.SnapshotV1.Validate(); err != nil {
		t.Fatalf("snapshot v1 validate: %v", err)
	}
	if err := fx.VersionedResult.SnapshotV2.Validate(); err != nil {
		t.Fatalf("snapshot v2 validate: %v", err)
	}
	tbl := &fx.VersionedResult.Rev1Layout.Root.Children[2]
	if len(tbl.Rows) != 3 {
		t.Fatalf("expected 3 failed task rows, got %d", len(tbl.Rows))
	}
	if !tbl.Rows[2].Cells[1].Unknown {
		t.Fatalf("expected row 2 unknown reason to have Unknown=true")
	}
	filtered := ApplyLocalTableFilterAndSort(tbl, "reason", "测试失败", "failed_at", false)
	if len(filtered) != 2 || filtered[0].RowID != "task-101" || filtered[1].RowID != "task-102" {
		t.Fatalf("filtered rows = %+v, want [task-101, task-102]", filtered)
	}
	sortedAll := ApplyLocalTableFilterAndSort(tbl, "", "", "reason", true)
	if len(sortedAll) != 3 || !sortedAll[2].Cells[1].Unknown {
		t.Fatalf("unknown cell must sort after known values without faking zero: %+v", sortedAll)
	}

	// 4. InvalidRef: forged binding is NOT verified; degraded markdown keeps trailing prose.
	if fx.InvalidRef.ForgedBindingResult.Verified || fx.InvalidRef.ForgedBindingResult.TrustLevel == model.ViewTrustHostVerified {
		t.Fatalf("forged binding in fixture must not be verified: %+v", fx.InvalidRef.ForgedBindingResult)
	}
	if len(fx.InvalidRef.UnknownVersionBlocks) != 3 || !fx.InvalidRef.UnknownVersionBlocks[1].Layout.Degraded || fx.InvalidRef.UnknownVersionBlocks[2].Kind != MessageBlockText {
		t.Fatalf("unknown version fixture must degrade locally and keep trailing prose: %+v", fx.InvalidRef.UnknownVersionBlocks)
	}
}

func TestGV01_PartialStreamingProjectionPreservesPlaceholdersAndSecurity(t *testing.T) {
	partialSrc := lines(
		`title = "生成中卡片"`,
		`root = Stack([workers, pending_metric])`,
		`workers = Slider("并发", 1, 8, 2)`,
	)
	layout := Project(partialSrc, ProjectOptions{AllowPartial: true})
	if layout.Degraded || layout.Root == nil {
		t.Fatalf("AllowPartial should preserve valid partial structure, got degraded=%v reasons=%v", layout.Degraded, layout.DegradeReasons)
	}
	if len(layout.Root.Children) != 2 || layout.Root.Children[1].Type != model.ProjectedNodePlaceholder {
		t.Fatalf("expected second child placeholder, got %+v", layout.Root.Children)
	}
	// Finalized mode (AllowPartial: false) must degrade unresolved placeholders.
	finalLayout := Project(partialSrc, ProjectOptions{AllowPartial: false})
	if !finalLayout.Degraded {
		t.Fatal("finalized projection must degrade unresolved placeholder")
	}
	// Even in streaming mode, raw HTML/IPC must still be rejected.
	unsafePartial := lines(
		`root = Stack([bad, pending_metric])`,
		`bad = Text("<script>alert(1)</script>")`,
	)
	if l := Project(unsafePartial, ProjectOptions{AllowPartial: true}); !l.Degraded {
		t.Fatal("streaming projection must still reject raw HTML")
	}
}
