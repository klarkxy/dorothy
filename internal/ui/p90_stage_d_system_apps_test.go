package ui

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"dorothy/internal/model"
)

func TestP90StageD_DualThemeTokensAndOfflineCSP(t *testing.T) {
	appIDs := []string{
		SystemAppSettingsID,
		SystemAppMemoryID,
		SystemAppScheduleID,
		SystemAppBoardID,
	}
	proj := SystemAppProjection{
		Base: ViewSnapshotProjection{
			Theme:    "light",
			FontSize: 14,
		},
		ViewBootstrap: &SystemViewBootstrap{
			AppID:        SystemAppSettingsID,
			ViewID:       "view-stage-d-1",
			NavEpoch:     1,
			Origin:       "dorothy-app://system-settings",
			ChannelToken: "tok-stage-d-test",
		},
	}

	for _, appID := range appIDs {
		for _, tc := range []struct {
			name       string
			dark       bool
			themeAttr  string
			wantColors []string
		}{
			{
				name:       "LightRoseStationery",
				dark:       false,
				themeAttr:  `data-theme="light"`,
				wantColors: []string{"#FAF7F4", "#A83862", "#2F7D4F", "#9A5B13", "#FFFFFF"},
			},
			{
				name:       "DarkNightSakuraPlum",
				dark:       true,
				themeAttr:  `data-theme="dark"`,
				wantColors: []string{"#161317", "#E58AAA", "#5CB883", "#F0B96B", "#1F1A20"},
			},
		} {
			t.Run(appID+"/"+tc.name, func(t *testing.T) {
				doc := RenderSystemAppHTML(appID, proj, tc.dark)
				for _, want := range []string{
					`default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data:;`,
					`data-offline="true"`,
					`data-trust-domain="system"`,
					tc.themeAttr,
					`系统 App · 本地可信`,
					`<div id="doro-app-root">`,
					"</div>\n<script>",
					`window.__dorothySystemApplyUpdate`,
				} {
					if !strings.Contains(doc, want) {
						t.Fatalf("%s (%s) missing required token/marker %q", appID, tc.name, want)
					}
				}
				for _, hex := range tc.wantColors {
					if !strings.Contains(strings.ToUpper(doc), strings.ToUpper(hex)) {
						t.Fatalf("%s (%s) missing Stage A dual-theme color %s", appID, tc.name, hex)
					}
				}
				if _, ok := extractSystemAppRootHTML(doc); !ok {
					t.Fatalf("%s (%s) failed extractSystemAppRootHTML in-place DOM patch contract", appID, tc.name)
				}
			})
		}
	}
}

func TestP90StageD_Screen05_MemoryProvenanceCognitionsAndSummarySpine(t *testing.T) {
	now := time.Date(2026, 12, 20, 17, 50, 0, 0, time.UTC)
	proj := SystemAppProjection{
		Agreements: []model.Agreement{
			{
				ID:          "ag-master-1",
				Text:        "汇报先给结论，下面用短列表",
				SourceMsgID: "msg-1217-01",
				SourceQuote: "以后汇报先给结论，下面用短列表。",
				Active:      true,
				CreatedAt:   now,
			},
			{
				ID:     "ag-missing-src",
				Text:   "待补录出处的约定",
				Active: true,
			},
			{
				ID:          "ag-inactive",
				Text:        "已撤回的旧约定",
				SourceMsgID: "msg-old",
				Active:      false,
			},
		},
		Cognitions: []model.Cognition{
			{
				ID:      "cog-1",
				Text:    "主仓库放在 H:\\Code\\，worktree 建在 H:\\Worktrees\\",
				Version: 3,
				Pinned:  true,
				Active:  true,
				History: []model.CognitionVersion{
					{Version: 3, Text: "主仓库放在 H:\\Code\\", Source: "master", Reason: "目录规范更新"},
				},
			},
			{
				ID:      "cog-inactive",
				Text:    "旧认知",
				Version: 1,
				Active:  false,
			},
		},
		Segments: []model.SegmentNode{
			{
				SegmentID: "seg-1219-03",
				Ref:       "main",
				Status:    model.SegmentStatusSealed,
				Handoff:   &model.SegmentHandoff{Source: "core", Summary: "更早的已归档交接"},
			},
			{
				SegmentID: "seg-1219-04",
				Ref:       "main",
				Status:    model.SegmentStatusSealed,
				Handoff:   &model.SegmentHandoff{Source: "dream", Summary: "阶段 A 主题与原语已完成"},
			},
			{
				SegmentID: "seg-1220-01",
				Ref:       "main",
				Status:    model.SegmentStatusSealed,
				Handoff:   &model.SegmentHandoff{Source: "core", Summary: "已封存交接块就绪"},
			},
			{
				SegmentID: "seg-1220-02",
				Ref:       "main",
				Status:    model.SegmentStatusActive,
			},
		},
		Dream: model.DreamState{
			DreamedSegmentIDs:     []string{"seg-1219-04"},
			CognitionStoreVersion: 7,
		},
	}

	doc := RenderSystemAppHTML(SystemAppMemoryID, proj, false)

	for _, want := range []string{
		`记忆与约定`,
		`aria-controls="panel-memory-spine"`,
		`id="panel-memory-spine" role="tabpanel" aria-labelledby="tab-memory-spine"`,
		`长期约定（2）`,
		`长期认知（1 · 存储版本 v7）`,
		`master 原话核验`,
		`待核验出处`,
		`核对本地原话`,
		`已置顶`,
		`data-section="summary-spine" data-readonly="true"`,
		`近期摘要主干（Summary Spine · 零推理滑窗）`,
		`data-spine-segment="seg-1219-04"`,
		`已封存 · 已做梦`,
		`data-spine-segment="seg-1220-01"`,
		`已封存 · 交接块就绪`,
		`data-spine-segment="seg-1220-02"`,
		`当前主线 main · 热缓存`,
		`做梦游标：已整理至 seg-1219-04 · 认知存储版本 v7`,
		`交接（core）：已封存交接块就绪`,
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("Screen 05 Memory HTML missing %q", want)
		}
	}
	// Sliding window of 3 should omit seg-1219-03 from spine nodes while keeping it in full segment list.
	if strings.Contains(doc, `data-spine-segment="seg-1219-03"`) {
		t.Fatal("Summary Spine sliding window should contain at most the 3 most recent segments")
	}
	if strings.Count(doc, "master 原话核验") != 1 {
		t.Fatalf("expected exactly 1 master 原话核验 badge, got %d", strings.Count(doc, "master 原话核验"))
	}
	if strings.Contains(doc, "已撤回的旧约定") {
		t.Fatal("inactive agreement must not be rendered in active agreements list")
	}
}

func TestP90StageD_Screen06_ReflexRulesRemindersAndZeroPrivilegeDreamCandidates(t *testing.T) {
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	proj := SystemAppProjection{
		Reminders: []model.Reminder{
			{
				ID:       "rem-1",
				Text:     "工作日早 08:00 吃早饭",
				CronExpr: "0 8 * * 1-5",
				FireAt:   now,
				Status:   model.ReminderActive,
			},
			{
				ID:     "rem-2",
				Text:   "已暂停的周报提醒",
				FireAt: now.Add(time.Hour),
				Status: model.ReminderPaused,
			},
		},
		ReflexRules: []model.ReflexRule{
			{
				ID:      "r1",
				Name:    "每日 08:00 失败任务汇总",
				Status:  model.ReflexRuleEnabled,
				Version: 2,
				Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, Timezone: "Asia/Shanghai"},
				Scope:   model.ReflexScopeSpec{AllowedActions: []model.ActionName{model.ActionTaskList}},
			},
			{
				ID:      "r2",
				Name:    "已暂停的巡检规则",
				Status:  model.ReflexRulePaused,
				Version: 1,
				Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent},
			},
		},
		Candidates: []model.ReflexCandidate{
			{
				ID:      "cand-dream-1",
				Title:   "core 单测失败时自动归档日志并附差异摘要",
				Summary: "近 5 次重复操作经验提炼",
				Origin:  model.ReflexOriginDream,
				Status:  model.ReflexCandidatePending,
				Scope:   model.ReflexScopeSpec{AllowedActions: []model.ActionName{model.ActionTaskList}},
			},
			{
				ID:             "cand-promoted-2",
				Title:          "已提升待试跑的告警归档候选",
				Summary:        "已进入草稿规则等待试跑与批准",
				Origin:         model.ReflexOriginDream,
				Status:         model.ReflexCandidatePending,
				PromotedRuleID: "rule-draft-2",
			},
		},
	}

	doc := RenderSystemAppHTML(SystemAppScheduleID, proj, false)

	for _, want := range []string{
		`反射规则与提醒`,
		`aria-controls="panel-schedule-candidates"`,
		`id="panel-schedule-candidates" role="tabpanel" aria-labelledby="tab-schedule-candidates"`,
		`role="switch"`,
		`aria-checked="true"`,
		`aria-checked="false"`,
		`aria-label="启用 r1：每日 08:00 失败任务汇总"`,
		`aria-label="启用 r2：已暂停的巡检规则"`,
		`aria-label="启用提醒 rem-1：工作日早 08:00 吃早饭"`,
		`<span class="doro-switch-thumb" aria-hidden="true"></span>`,
		`免模型执行`,
		`Asia/Shanghai`,
		`已由主人暂停`,
		`data-section="dream-candidates"`,
		`data-candidate-id="cand-dream-1" data-zero-privilege="true"`,
		`做梦提炼的反射候选（待审批 · 当前无执行权）`,
		`零执行权限`,
		`审批前不会进入调度器`,
		`data-requires-dryrun-approval="true"`,
		`data-doro-action="reflex.test_run" data-doro-target="rule-draft-2"`,
		`data-doro-action="reflex.enable" data-doro-target="rule-draft-2"`,
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("Screen 06 Schedule/Reflex HTML missing %q", want)
		}
	}
}

func TestP90StageD_Screen07_SettingsDualToggleModelPolicyAndRequestedVsEffective(t *testing.T) {
	proj := SystemAppProjection{
		ConfigView: &model.ConfigView{
			Version:        5,
			Theme:          "light",
			FontSize:       14,
			ModelAvailable: true,
			NeedsRotation:  true,
			Saved: &model.HarnessSelectionView{
				Harness: model.HarnessClaude,
				Model:   "claude-sonnet-4",
			},
			Actual: &model.HarnessSelectionView{
				Harness:            model.HarnessOpenCode,
				Model:              "deepseek-v4.1-flash",
				VerificationStatus: model.VerifyStatusVerified,
			},
			Pending: &model.HarnessSelectionView{
				Harness:         model.HarnessClaude,
				Model:           "claude-sonnet-4",
				EffectiveTiming: "next_segment",
			},
		},
		Harnesses: []model.HarnessSummaryView{
			{
				ID:           "claude",
				Name:         "Claude Code",
				Availability: model.AvailabilityAvailable,
				Policy:       model.DefaultHarnessPolicy("claude"),
				Models: []model.EffectiveModelPermission{
					{HarnessID: "claude", ModelID: "claude-sonnet-4", AllowUse: true, AllowAutonomous: true},
					{HarnessID: "claude", ModelID: "claude-opus-4", AllowUse: true, AllowAutonomous: false},
					{HarnessID: "claude", ModelID: "claude-disabled", AllowUse: false, AllowAutonomous: false},
				},
			},
		},
	}

	doc := RenderSystemAppHTML(SystemAppSettingsID, proj, false)

	for _, want := range []string{
		`各底座探测与双向模型权限`,
		`aria-controls="panel-settings-models"`,
		`id="panel-settings-models" role="tabpanel" aria-labelledby="tab-settings-models"`,
		`严格区分「允许使用」与「允许自主调用」`,
		`请求值与实际生效值存在差异 · 生效时机：next_segment`,
		`data-doro-switch-action="model.policy.set"`,
		`data-doro-switch-field="allow_use"`,
		`data-doro-switch-field="allow_autonomous"`,
		`data-doro-harness="claude"`,
		`data-doro-model="claude-opus-4"`,
		`允许使用`,
		`允许自主调用`,
		`主线默认`,
		`仅手动选择`,
		`已禁止使用`,
		`aria-labelledby="`,
		`玫瑰与信笺（浅色）`,
		`夜樱与梅紫（暗色）`,
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("Screen 07 Settings HTML missing %q", want)
		}
	}

	// Verify matched requested vs effective renders the synchronized emerald badge.
	projMatched := proj
	projMatched.ConfigView = &model.ConfigView{
		Version:        6,
		Theme:          "dark",
		FontSize:       14,
		ModelAvailable: true,
		Saved:          &model.HarnessSelectionView{Harness: model.HarnessClaude, Model: "claude-sonnet-4"},
		Actual:         &model.HarnessSelectionView{Harness: model.HarnessClaude, Model: "claude-sonnet-4", VerificationStatus: model.VerifyStatusVerified},
	}
	matchedDoc := RenderSystemAppHTML(SystemAppSettingsID, projMatched, true)
	if !strings.Contains(matchedDoc, `当前主线生效中 · 请求值与实际值一致`) {
		t.Fatal("expected synchronized requested-vs-effective emerald banner when saved matches actual")
	}

	// End-to-end WebView dispatch for model.policy.set via SystemAppHost (zero agent wake).
	acpFactory := &p215CountingACPFactory{}
	eng := newP215Engine(t, false, acpFactory)
	st := NewState(eng)
	fakeWV := NewFakeWebViewBackend()
	st.SetWebViewBackend(fakeWV)
	defer st.Shutdown()

	if _, err := st.OpenSystemApp(SystemAppSettingsID); err != nil {
		t.Fatalf("OpenSystemApp settings: %v", err)
	}
	bSet, _ := st.Sidebar().BindingFor(SystemAppSettingsID)
	allowUse := true
	allowAuto := false
	rawParams, _ := json.Marshal(model.ModelPolicySetRequest{
		HarnessID:       string(model.HarnessClaude),
		ModelID:         "claude-opus-4-6",
		AllowUse:        &allowUse,
		AllowAutonomous: &allowAuto,
	})
	rawMsg, _ := json.Marshal(SystemWebViewMessage{
		Kind:         "action",
		ViewID:       bSet.ViewID,
		NavEpoch:     bSet.NavEpoch,
		Origin:       bSet.Origin,
		ChannelToken: bSet.ChannelToken,
		Action:       model.ActionModelPolicySet,
		TargetID:     string(model.HarnessClaude),
		Params:       rawParams,
	})
	replyRaw, err := st.SystemApps().HandleWebViewMessage(context.Background(), string(rawMsg))
	if err != nil {
		t.Fatalf("HandleWebViewMessage(model.policy.set): %v", err)
	}
	var rep SystemWebViewReply
	if err := json.Unmarshal([]byte(replyRaw), &rep); err != nil || !rep.OK || rep.Effective != "immediate" || rep.WokeAgent {
		t.Fatalf("expected immediate model.policy.set success with zero wake, got %+v", rep)
	}
	if acpFactory.prompts.Load() != 0 {
		t.Fatalf("model.policy.set must not wake agent, prompts=%d", acpFactory.prompts.Load())
	}
}

func TestP90StageD_Screen08_OfflineModelFreeRecoveryAndLifeLoop(t *testing.T) {
	proj := SystemAppProjection{
		Base: ViewSnapshotProjection{
			PendingQueue:   2,
			ActiveReminder: 3,
			CoreOffline:    false,
		},
		ConfigView: &model.ConfigView{
			Version:        4,
			Theme:          "light",
			ModelAvailable: false,
			Standalone:     true,
			WaitingReason:  "OpenCode 登录凭据已过期 (AUTH_EXPIRED)",
			Saved: &model.HarnessSelectionView{
				Harness: model.HarnessOpenCode,
				Model:   "deepseek-v4.1-flash",
			},
		},
		Harnesses: []model.HarnessSummaryView{
			{
				ID:                 string(model.HarnessOpenCode),
				Name:               "OpenCode",
				Availability:       model.AvailabilityUnauthenticated,
				AvailabilityReason: "本地 OAuth 会话已失效",
			},
			{
				ID:           string(model.HarnessClaude),
				Name:         "Claude Code",
				Availability: model.AvailabilityAvailable,
				Models: []model.EffectiveModelPermission{
					{HarnessID: string(model.HarnessClaude), ModelID: "claude-sonnet-4", AllowUse: true, AllowAutonomous: true},
				},
			},
		},
		ReflexRules: []model.ReflexRule{
			{ID: "r1", Name: "早报汇总", Status: model.ReflexRuleEnabled},
			{ID: "r2", Name: "PR 通知", Status: model.ReflexRuleEnabled},
		},
	}

	doc := RenderSystemAppHTML(SystemAppSettingsID, proj, false)
	for _, want := range []string{
		`data-section="offline-recovery" data-offline-lifeloop="true"`,
		`Core 运行中 · 暂无可用模型（离线生命循环恢复）`,
		`已安全落盘 · 待处理留言 (2) · 保留原话`,
		`OpenCode 登录凭据已过期 (AUTH_EXPIRED)`,
		`data-doro-action="harness.probe" data-doro-target="opencode"`,
		`重新探测登录态`,
		`切换主线至 Claude Code 并处理待办 (2)`,
		`data-doro-action="config.set"`,
		`无模型期间仍在守护的 Core 能力`,
		`4 项核心能力均在线`,
		`活跃提醒 3 条`,
		`2 条运行中 · 免模型执行`,
		`排队留言 2 条已持久化`,
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("Screen 08 offline recovery HTML missing %q", want)
		}
	}

	// Verify standalone engine InspectRecoveryStatus + RenderOfflineRecoveryHTML + ExecuteRecoveryAction.
	eng := newP215Engine(t, true, nil)
	st := NewState(eng)
	st.SetWebViewBackend(UnavailableWebViewBackend{Reason: "headless offline check"})
	defer st.Shutdown()

	// Seed a queued owner message and an active reminder while standalone (zero models).
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "恢复后请帮我继续看 PR #90"}); err != nil {
		t.Fatalf("seed queued message: %v", err)
	}
	fireAt := time.Now().Add(30 * time.Minute)
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}
	remRaw, _ := json.Marshal(model.ReminderAddRequest{Text: "离线提醒照常运行", FireAt: &fireAt})
	if _, err := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{Action: model.ActionReminderAdd, Params: remRaw}); err != nil {
		t.Fatalf("add reminder: %v", err)
	}

	rec := st.SystemApps().InspectRecoveryStatus(context.Background())
	if rec.ModelRequired || !rec.CoreReachable || rec.ActiveReminders < 1 {
		t.Fatalf("unexpected recovery status: %+v", rec)
	}
	recHTML := RenderOfflineRecoveryHTML(rec, true)
	for _, want := range []string{
		`data-system-app="offline-recovery"`,
		`data-theme="dark"`,
		`#161317`,
		`#F0B96B`,
		`Core 生命循环正常运行`,
		`无模型期间仍在守护的 Core 能力`,
		`dorothy config rollback`,
	} {
		if !strings.Contains(recHTML, want) {
			t.Fatalf("RenderOfflineRecoveryHTML missing %q", want)
		}
	}

	// Recovery entry forbids unrelated mutating actions fail-closed.
	if _, err := st.SystemApps().ExecuteRecoveryAction(context.Background(), model.ActionAgreementRemove, nil, nil); !errors.Is(err, ErrViewActionForbidden) {
		t.Fatalf("expected ErrViewActionForbidden for disallowed recovery action, got %v", err)
	}
}

type stageDConflictPatchTarget struct {
	currentRev  string
	currentText string
}

func (t *stageDConflictPatchTarget) Capabilities() CollabWriteCapability {
	return WriteCapScopedRevisionPatch
}

func (t *stageDConflictPatchTarget) Authorized(string, uint64, string, string) bool {
	return true
}

func (t *stageDConflictPatchTarget) ApplyScopedPatch(_ context.Context, req CollabPatchRequest) (CollabPatchReceipt, error) {
	if req.ExpectedRevision != t.currentRev {
		return CollabPatchReceipt{
			Applied:         false,
			CurrentRevision: t.currentRev,
			CurrentText:     t.currentText,
			AnchorValid:     true,
			ConflictReason:  ConflictRevisionMismatch,
		}, nil
	}
	return CollabPatchReceipt{
		Applied:         true,
		NewRevision:     "v15",
		CurrentRevision: "v15",
		AnchorValid:     true,
	}, nil
}

func TestP90StageD_Screen03_ExternalSandboxNonOverwriteCollabCards(t *testing.T) {
	// 1. Fail-closed nil result -> External Sandbox read-only observation.
	nilCard := BuildCollabSuggestionCard(nil, "")
	if nilCard.TrustDomain != TrustDomainExternalSandbox || !nilCard.ReadOnlyObservation || !nilCard.DraftPreserved {
		t.Fatalf("nil result must fail-closed to read-only external sandbox with draft preserved: %+v", nilCard)
	}
	if nilCard.ModeBadge != "非覆盖模式" {
		t.Fatalf("expected 非覆盖模式, got %q", nilCard.ModeBadge)
	}

	// 2. ParseUnifiedDiffLines extracts removed/added/context lines cleanly.
	diff := BuildUnifiedDiff("当前现稿 (rev v15)", "建议修改", "原文第一行\n旧文案段落", "原文第一行\n新改写段落")
	lines := ParseUnifiedDiffLines(diff)
	if len(lines) != 3 || lines[0].Kind != "context" || lines[0].Text != "原文第一行" {
		t.Fatalf("unexpected parsed diff lines: %+v", lines)
	}
	var sawRemoved, sawAdded bool
	for _, dl := range lines[1:] {
		if dl.Kind == "removed" && dl.Text == "旧文案段落" {
			sawRemoved = true
		}
		if dl.Kind == "added" && dl.Text == "新改写段落" {
			sawAdded = true
		}
	}
	if !sawRemoved || !sawAdded {
		t.Fatalf("expected both removed and added diff lines, got: %+v", lines)
	}

	// 3. Real CollabEditCoordinator version conflict preserves owner draft and renders Screen 03 card.
	_, _, _, _, ctxCoord, collab, _, _, _ := setupP219WritingHarness(t, true)
	if _, err := ctxCoord.FreezeTargetForRequest(context.Background(), FreezeTargetRequest{
		RequestID:        "req-stage-d-collab",
		MessageText:      "把这段改得更克制一点",
		Source:           TriggerMasterMessage,
		Caller:           ContextCallerMainTurn,
		Need:             AppContextNeedBusinessRevision,
		AutoDetectDeixis: true,
	}); err != nil {
		t.Fatalf("FreezeTargetForRequest: %v", err)
	}

	res, err := collab.ApplyProposal(context.Background(), CollabApplyRequest{
		RequestID:       "req-stage-d-collab",
		Caller:          ContextCallerMainTurn,
		Target:          &stageDConflictPatchTarget{currentRev: "16", currentText: "主人刚改好的现稿 <script>alert(1)</script>"},
		OriginalExcerpt: "旧文案 <script>alert(1)</script>",
		ProposedText:    "桃乐丝仅读取显式锁定段落并在核对版本后生成建议。",
	})
	if err != nil {
		t.Fatalf("ApplyProposal: %v", err)
	}
	if res.Status != CollabStatusConflict || !res.DraftPreserved {
		t.Fatalf("expected conflict with DraftPreserved=true, got %+v", res)
	}

	card := BuildCollabSuggestionCard(res, TrustDomainExternalSandbox)
	if card.ModeBadge != "版本冲突 · 已保留现稿" || !card.DraftPreserved || len(card.DiffLines) == 0 {
		t.Fatalf("unexpected conflict suggestion card: %+v", card)
	}
	foundRebase := false
	for _, act := range card.Actions {
		if act.Action == ResolutionRebaseAndReapply && act.Primary {
			foundRebase = true
		}
	}
	if !foundRebase {
		t.Fatalf("expected primary ResolutionRebaseAndReapply action on revision conflict card, got %+v", card.Actions)
	}

	for _, dark := range []bool{false, true} {
		cardHTML := RenderCollabSuggestionCardHTML(card, dark)
		for _, want := range []string{
			`data-collab-card="true"`,
			`data-trust-domain="external_sandbox"`,
			`data-draft-preserved="true"`,
			`data-collab-safety-strip="true"`,
			`外部沙箱 · 只读观察`,
			`绝不静默覆盖你的本地草稿`,
			`版本冲突 · 已保留现稿`,
			`data-diff-kind="removed"`,
			`data-diff-kind="added"`,
			`data-collab-resolution="rebase_reapply"`,
			`&lt;script&gt;alert(1)&lt;/script&gt;`,
		} {
			if !strings.Contains(cardHTML, want) {
				t.Fatalf("Screen 03 collab card HTML (dark=%v) missing %q", dark, want)
			}
		}
		if strings.Contains(cardHTML, "<script>alert(1)</script>") {
			t.Fatal("Screen 03 collab card HTML failed to escape raw <script> tag!")
		}
	}
}

func TestP90StageD_GeminiReviewRegressions(t *testing.T) {
	// 1. CoreOffline=true & CoreReachable=false MUST render honest Core-unreachable alert,
	//    NEVER claiming "Core 运行中", "Core 生命循环正常运行", or "4 项核心能力均在线".
	t.Run("CoreOfflineAndUnreachableHonestDiagnostics", func(t *testing.T) {
		settingsDoc := RenderSystemAppHTML(SystemAppSettingsID, SystemAppProjection{
			Base: ViewSnapshotProjection{
				CoreOffline: true,
				Theme:       "light",
				FontSize:    14,
			},
		}, false)
		for _, want := range []string{
			`data-core-offline="true"`,
			`data-core-reachable="false"`,
			`role="alert"`,
			`Core 暂不可达 · 本地只读诊断`,
			`Core 连接已断开`,
			`等待 Core 重连后核实`,
		} {
			if !strings.Contains(settingsDoc, want) {
				t.Fatalf("CoreOffline Settings HTML missing %q", want)
			}
		}
		for _, forbid := range []string{
			`Core 运行中`,
			`Core 生命循环正常运行`,
			`4 项核心能力均在线`,
		} {
			if strings.Contains(settingsDoc, forbid) {
				t.Fatalf("CoreOffline Settings HTML must not falsely display %q", forbid)
			}
		}

		recDoc := RenderOfflineRecoveryHTML(MinimalRecoveryStatus{
			CoreReachable: false,
			LastError:     "ipc dial refused",
			CLICommands:   []string{"dorothy status"},
		}, true)
		for _, want := range []string{
			`data-core-offline="true"`,
			`data-core-reachable="false"`,
			`role="alert"`,
			`Core 暂不可达 · 本地只读诊断`,
			`ipc dial refused`,
			`dorothy status`,
		} {
			if !strings.Contains(recDoc, want) {
				t.Fatalf("CoreReachable=false recovery HTML missing %q", want)
			}
		}
		for _, forbid := range []string{
			`Core 运行中`,
			`Core 生命循环正常运行`,
			`4 项核心能力均在线`,
		} {
			if strings.Contains(recDoc, forbid) {
				t.Fatalf("CoreReachable=false recovery HTML must not falsely display %q", forbid)
			}
		}
	})

	// 2. Reflex rule action buttons align with rule.Status (revoked disables all 4 actions;
	//    enabled disables resume; paused disables pause).
	t.Run("ReflexRuleActionsRespectStatus", func(t *testing.T) {
		doc := RenderSystemAppHTML(SystemAppScheduleID, SystemAppProjection{
			ReflexRules: []model.ReflexRule{
				{ID: "r-revoked", Name: "已撤销规则", Status: model.ReflexRuleRevoked, Version: 1, Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule}},
				{ID: "r-enabled", Name: "运行中规则", Status: model.ReflexRuleEnabled, Version: 1, Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule}},
				{ID: "r-paused", Name: "已暂停规则", Status: model.ReflexRulePaused, Version: 1, Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule}},
			},
		}, false)

		for _, want := range []string{
			`<button type="button" disabled aria-disabled="true" data-doro-action="reflex.test_run" data-doro-target="r-revoked">`,
			`<button type="button" disabled aria-disabled="true" data-doro-action="reflex.pause" data-doro-target="r-revoked">`,
			`<button type="button" disabled aria-disabled="true" data-doro-action="reflex.resume" data-doro-target="r-revoked">`,
			`<button type="button" disabled aria-disabled="true" data-doro-action="reflex.revoke" data-doro-target="r-revoked">`,
			`data-rule-terminal="true"`,
			`<button type="button" data-doro-action="reflex.pause" data-doro-target="r-enabled">`,
			`<button type="button" disabled aria-disabled="true" data-doro-action="reflex.resume" data-doro-target="r-enabled">`,
			`<button type="button" disabled aria-disabled="true" data-doro-action="reflex.pause" data-doro-target="r-paused">`,
			`<button type="button" data-doro-action="reflex.resume" data-doro-target="r-paused">`,
		} {
			if !strings.Contains(doc, want) {
				t.Fatalf("Schedule HTML missing expected status-gated action button %q", want)
			}
		}
	})

	// 3. In-place DOM update script preserves active segmented tab selection across refreshes.
	t.Run("InPlaceUpdatePreservesActiveTab", func(t *testing.T) {
		doc := RenderSystemAppHTML(SystemAppSettingsID, SystemAppProjection{}, false)
		for _, want := range []string{
			`var activeTabIDs = [];`,
			`root.querySelectorAll('[role="tab"][aria-selected="true"]')`,
			`var savedTab = document.getElementById(activeTabIDs[ti]);`,
		} {
			if !strings.Contains(doc, want) {
				t.Fatalf("in-place update script missing active-tab preservation hook %q", want)
			}
		}
	})

	// 4. Summary Spine orders segments chronologically when CreatedAt timestamps are out of order.
	t.Run("SummarySpineChronologicalOrdering", func(t *testing.T) {
		t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
		doc := RenderSystemAppHTML(SystemAppMemoryID, SystemAppProjection{
			Segments: []model.SegmentNode{
				{SegmentID: "seg-newest", Ref: "main", Status: model.SegmentStatusActive, CreatedAt: t0.Add(3 * time.Hour)},
				{SegmentID: "seg-oldest", Ref: "main", Status: model.SegmentStatusSealed, CreatedAt: t0},
				{SegmentID: "seg-mid-2", Ref: "main", Status: model.SegmentStatusSealed, CreatedAt: t0.Add(2 * time.Hour)},
				{SegmentID: "seg-mid-1", Ref: "main", Status: model.SegmentStatusSealed, CreatedAt: t0.Add(1 * time.Hour)},
			},
		}, false)
		if strings.Contains(doc, `data-spine-segment="seg-oldest"`) {
			t.Fatal("oldest segment should be outside the 3-node chronological Summary Spine window")
		}
		i1 := strings.Index(doc, `data-spine-segment="seg-mid-1"`)
		i2 := strings.Index(doc, `data-spine-segment="seg-mid-2"`)
		i3 := strings.Index(doc, `data-spine-segment="seg-newest"`)
		if i1 < 0 || i2 < 0 || i3 < 0 || i1 >= i2 || i2 >= i3 {
			t.Fatalf("expected chronological spine order seg-mid-1 < seg-mid-2 < seg-newest, got indices %d, %d, %d", i1, i2, i3)
		}
	})

	// 5. Positive assertions for ExecuteRecoveryAction(ActionModelPolicySet & ActionHarnessProbe).
	t.Run("ExecuteRecoveryActionAllowsModelPolicySetAndHarnessProbe", func(t *testing.T) {
		eng := newP215Engine(t, false, &p215CountingACPFactory{})
		st := NewState(eng)
		st.SetWebViewBackend(UnavailableWebViewBackend{Reason: "webview unavailable for recovery test"})
		defer st.Shutdown()

		allowUse := true
		allowAuto := false
		resp, err := st.SystemApps().ExecuteRecoveryAction(context.Background(), model.ActionModelPolicySet, model.ModelPolicySetRequest{
			HarnessID:       string(model.HarnessClaude),
			ModelID:         "claude-opus-4-6",
			AllowUse:        &allowUse,
			AllowAutonomous: &allowAuto,
		}, nil)
		if err != nil || !resp.Changed {
			t.Fatalf("ExecuteRecoveryAction(model.policy.set) failed: resp=%+v err=%v", resp, err)
		}

		// ActionHarnessProbe is permitted by recovery allowlist (must not return ErrViewActionForbidden).
		_, probeErr := st.SystemApps().ExecuteRecoveryAction(context.Background(), model.ActionHarnessProbe, map[string]string{
			"harness_id": string(model.HarnessClaude),
		}, nil)
		if errors.Is(probeErr, ErrViewActionForbidden) {
			t.Fatalf("ExecuteRecoveryAction(harness.probe) must not be forbidden, got %v", probeErr)
		}
	})

	// 6. BuildCollabSuggestionCard & RenderCollabSuggestionCardHTML align copy & palette with TrustDomain.
	t.Run("CollabSuggestionCardMatchesTrustDomain", func(t *testing.T) {
		mcpCard := BuildCollabSuggestionCard(&CollabApplyResult{
			Status:          CollabStatusSuggestionOnly,
			DraftPreserved:  true,
			CurrentRevision: "v8",
		}, TrustDomainMCP)
		if !strings.Contains(mcpCard.SafetyBanner, "MCP App") {
			t.Fatalf("expected MCP safety banner copy, got %q", mcpCard.SafetyBanner)
		}
		mcpHTML := RenderCollabSuggestionCardHTML(mcpCard, false)
		mcpTok := TrustDomainTokensFor(TrustDomainMCP, false)
		if !strings.Contains(mcpHTML, colorToCSS(mcpTok.BannerBg)) || !strings.Contains(mcpHTML, colorToCSS(mcpTok.Foreground)) {
			t.Fatalf("expected MCP trust colors (%s / %s) in rendered card", colorToCSS(mcpTok.BannerBg), colorToCSS(mcpTok.Foreground))
		}

		sysCard := BuildCollabSuggestionCard(&CollabApplyResult{
			Status:         CollabStatusSuggestionOnly,
			DraftPreserved: true,
		}, TrustDomainSystem)
		if !strings.Contains(sysCard.SafetyBanner, "系统 App") {
			t.Fatalf("expected System App safety banner copy, got %q", sysCard.SafetyBanner)
		}
		sysHTML := RenderCollabSuggestionCardHTML(sysCard, false)
		sysTok := TrustDomainTokensFor(TrustDomainSystem, false)
		if !strings.Contains(sysHTML, colorToCSS(sysTok.BannerBg)) || !strings.Contains(sysHTML, colorToCSS(sysTok.Foreground)) {
			t.Fatalf("expected System App trust colors (%s / %s) in rendered card", colorToCSS(sysTok.BannerBg), colorToCSS(sysTok.Foreground))
		}
	})
}

func TestP90StageD_CodexReviewRegressions(t *testing.T) {
	// 1. In-place #doro-app-root refresh carries updated theme/font CSS vars and
	//    updates #doro-theme-vars & body[data-theme] while keeping drafts/tab/scroll intact.
	t.Run("LiveAppearanceUpdateInsideInPlaceDOMRefresh", func(t *testing.T) {
		lightDoc := RenderSystemAppHTML(SystemAppSettingsID, SystemAppProjection{
			Base: ViewSnapshotProjection{Theme: "light", FontSize: 14, FontFamily: ""},
		}, false)
		darkDoc := RenderSystemAppHTML(SystemAppSettingsID, SystemAppProjection{
			Base: ViewSnapshotProjection{Theme: "dark", FontSize: 18, FontFamily: "SimSun"},
		}, true)

		if !strings.Contains(lightDoc, `<style id="doro-theme-vars">`) || !strings.Contains(lightDoc, `document.getElementById("doro-theme-vars")`) {
			t.Fatal("expected initial Settings HTML to mount #doro-theme-vars and sync hook")
		}
		darkRoot, ok := extractSystemAppRootHTML(darkDoc)
		if !ok {
			t.Fatal("extractSystemAppRootHTML failed on dark Settings HTML")
		}
		for _, want := range []string{
			`id="doro-theme-sync"`,
			`data-theme="dark"`,
			`--doro-canvas: #161317;`,
			`--doro-primary: #E58AAA;`,
			`--doro-font-size: 18px;`,
			`SimSun`,
		} {
			if !strings.Contains(darkRoot, want) {
				t.Fatalf("extracted #doro-app-root payload missing live appearance sync token %q", want)
			}
		}

		// End-to-end live Core EventConfigChanged -> RefreshOpenSystemViews Eval push!
		eng := newP215Engine(t, false, &p215CountingACPFactory{})
		st := NewState(eng)
		fakeWV := NewFakeWebViewBackend()
		st.SetWebViewBackend(fakeWV)
		defer st.Shutdown()

		if _, err := st.OpenSystemApp(SystemAppSettingsID); err != nil {
			t.Fatalf("OpenSystemApp settings: %v", err)
		}
		if err := st.SystemApps().RecordLocalEdit(SystemAppSettingsID, "未提交称呼草稿", 210); err != nil {
			t.Fatalf("RecordLocalEdit: %v", err)
		}
		inst := fakeWV.Instances()[0]
		initialHTML := inst.HTML()
		inst.SetEvalHandler(func(string) (any, error) { return true, nil })

		evCh, unsub := eng.Subscribe()
		defer unsub()
		for len(evCh) > 0 {
			<-evCh
		}

		darkTheme := "dark"
		fs18 := 18
		fontSimSun := "SimSun"
		rawPatch, _ := json.Marshal(model.ConfigSetRequest{
			Theme:      &darkTheme,
			FontSize:   &fs18,
			FontFamily: &fontSimSun,
		})
		if _, err := eng.InvokeAction(context.Background(), model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner-cli"}, model.ActionInvokeRequest{
			Action: model.ActionConfigSet,
			Params: rawPatch,
		}); err != nil {
			t.Fatalf("config.set appearance: %v", err)
		}
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		for {
			select {
			case ev := <-evCh:
				st.ApplyEvent(ev)
				if ev.Kind == model.EventConfigChanged {
					goto checkAppearanceEval
				}
			case <-timer.C:
				t.Fatal("timed out waiting for EventConfigChanged")
			}
		}
	checkAppearanceEval:
		evals := inst.EvalHistory()
		if len(evals) == 0 {
			t.Fatal("expected in-place Eval refresh after appearance change")
		}
		lastEval := evals[len(evals)-1]
		for _, want := range []string{
			`__dorothySystemApplyUpdate`,
			`doro-theme-sync`,
			`#161317`,
			`18px`,
			`SimSun`,
			`未提交称呼草稿`,
		} {
			if !strings.Contains(lastEval, want) {
				t.Fatalf("in-place Eval payload missing %q; eval=%s", want, lastEval)
			}
		}
		if inst.HTML() != initialHTML {
			t.Fatal("expected in-place appearance refresh to avoid full LoadHTML teardown")
		}
	})

	// 2. One-click offline recovery MUST filter strictly to policy-allowed models
	//    and disable the recovery button when all models on a harness are forbidden.
	t.Run("OfflineRecoveryBlocksPolicyForbiddenModels", func(t *testing.T) {
		allForbidden := model.HarnessSummaryView{
			ID:           string(model.HarnessClaude),
			Name:         "Claude Code",
			Availability: model.AvailabilityAvailable,
			Policy:       model.DefaultHarnessPolicy(string(model.HarnessClaude)),
			Models: []model.EffectiveModelPermission{
				{HarnessID: string(model.HarnessClaude), ModelID: "claude-sonnet-4", AllowUse: false, AllowAutonomous: false},
				{HarnessID: string(model.HarnessClaude), ModelID: "claude-opus-4", AllowUse: false, AllowAutonomous: false},
			},
		}
		if mid, ok, reason := selectRecoveryModel(allForbidden); ok || mid != "" || reason == "" {
			t.Fatalf("expected all-forbidden harness blocked, got mid=%q ok=%v reason=%q", mid, ok, reason)
		}

		emptyAllowlist := model.HarnessSummaryView{
			ID:           string(model.HarnessCodex),
			Name:         "Codex CLI",
			Availability: model.AvailabilityAvailable,
			Policy:       model.HarnessPolicy{HarnessID: string(model.HarnessCodex), Mode: model.PolicyModeAllowlist},
		}
		if mid, ok, reason := selectRecoveryModel(emptyAllowlist); ok || mid != "" || reason == "" {
			t.Fatalf("expected empty allowlist harness blocked, got mid=%q ok=%v reason=%q", mid, ok, reason)
		}

		mixedHarness := model.HarnessSummaryView{
			ID:           "mixed-cli",
			Name:         "Mixed CLI",
			Availability: model.AvailabilityAvailable,
			Policy:       model.DefaultHarnessPolicy("mixed-cli"),
			Models: []model.EffectiveModelPermission{
				{HarnessID: "mixed-cli", ModelID: "forbidden-model", AllowUse: false},
				{HarnessID: "mixed-cli", ModelID: "allowed-model", AllowUse: true},
			},
		}
		if mid, ok, _ := selectRecoveryModel(mixedHarness); !ok || mid != "allowed-model" {
			t.Fatalf("expected selectRecoveryModel to pick allowed-model, got mid=%q ok=%v", mid, ok)
		}

		doc := RenderSystemAppHTML(SystemAppSettingsID, SystemAppProjection{
			Base: ViewSnapshotProjection{PendingQueue: 1},
			ConfigView: &model.ConfigView{
				Version:        2,
				ModelAvailable: false,
				Standalone:     true,
				WaitingReason:  "OpenCode 凭据已过期",
				Saved:          &model.HarnessSelectionView{Harness: model.HarnessOpenCode, Model: "deepseek-v4.1-flash"},
			},
			Harnesses: []model.HarnessSummaryView{allForbidden, mixedHarness},
		}, false)

		for _, want := range []string{
			`data-recovery-harness="claude" data-recovery-blocked="policy"`,
			`无可用授权模型`,
			`disabled aria-disabled="true" data-recovery-blocked="policy"`,
			`切换主线至 Claude Code（策略已禁用全部模型）`,
			`data-recovery-harness="mixed-cli"`,
			`allowed-model`,
		} {
			if !strings.Contains(doc, want) {
				t.Fatalf("Offline recovery HTML missing expected policy-gated content %q", want)
			}
		}
		if strings.Contains(doc, `&#34;model&#34;:&#34;claude-sonnet-4&#34;`) || strings.Contains(doc, `&#34;model&#34;:&#34;forbidden-model&#34;`) {
			t.Fatal("offline recovery must never wire a policy-forbidden model into config.set params")
		}
	})
}

func TestLiveE2EPollFixes_SystemAppsUXAndLocalTime(t *testing.T) {
	// P1-1: Schedule renders reminder fire times in the user's local timezone (Go + JS),
	// never displaying UTC wall-clock time as if it were local time.
	t.Run("P1_1_ScheduleLocalTimezoneDisplay", func(t *testing.T) {
		origLocal := time.Local
		time.Local = time.FixedZone("CST", 8*3600)
		defer func() { time.Local = origLocal }()

		utcFire := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC) // 09:00 CST
		doc := RenderSystemAppHTML(SystemAppScheduleID, SystemAppProjection{
			Reminders: []model.Reminder{
				{
					ID:     "rem-tz-1",
					Text:   "明天早上九点开会",
					FireAt: utcFire,
					Status: model.ReminderActive,
				},
				{
					ID:       "rem-tz-2",
					Text:     "每周例会",
					CronExpr: "0 9 * * 1",
					Timezone: "Asia/Shanghai",
					FireAt:   utcFire,
					Status:   model.ReminderPaused,
				},
			},
		}, false)

		for _, want := range []string{
			`<time datetime="2026-12-25T01:00:00Z" data-doro-local-time="2026-12-25T01:00:00Z">2026-12-25 09:00</time>`,
			`0 9 * * 1 <span class="badge-muted">Asia/Shanghai</span> · 下次 <time datetime="2026-12-25T01:00:00Z"`,
			`function formatLocalTimes(scope)`,
			`formatLocalTimes(document);`,
			`formatLocalTimes(root);`,
		} {
			if !strings.Contains(doc, want) {
				t.Fatalf("Schedule HTML missing local timezone token %q", want)
			}
		}
		if strings.Contains(doc, `>2026-12-25 01:00<`) {
			t.Fatal("Schedule HTML must not render UTC 01:00 as visible reminder time when local timezone is UTC+8")
		}
	})

	// P1-3: Settings tabs genuinely hide inactive tabpanels, collapse uninstalled CLIs
	// inside <details>, and display friendly short model names with raw IDs in tooltips.
	t.Run("P1_3_SettingsTabsCollapsedCLIsAndFriendlyModelNames", func(t *testing.T) {
		cases := map[string]string{
			"m:custom_provider%3Amagpie:remote-magpie~group~deepseek-v4.1-flash:v:thinking": "deepseek-v4.1-flash · thinking",
			"m:custom_provider%3Amagpie:remote-magpie~group~deepseek-v4.1-flash":            "deepseek-v4.1-flash",
			"m:minimax:MiniMax-M4:v:thinking":                                               "MiniMax-M4 · thinking",
			"m:anthropic:claude-sonnet-4-5:v:default":                                       "claude-sonnet-4-5",
			"openrouter/anthropic/claude-opus-4":                                            "claude-opus-4",
			"claude-sonnet-4":                                                               "claude-sonnet-4",
		}
		for raw, want := range cases {
			if got := formatFriendlyModelID(raw); got != want {
				t.Fatalf("formatFriendlyModelID(%q) = %q, want %q", raw, got, want)
			}
		}

		rawModel := "m:custom_provider%3Amagpie:remote-magpie~group~deepseek-v4.1-flash:v:thinking"
		doc := RenderSystemAppHTML(SystemAppSettingsID, SystemAppProjection{
			ConfigView: &model.ConfigView{
				Version:        3,
				Theme:          "light",
				FontSize:       14,
				ModelAvailable: true,
				Saved:          &model.HarnessSelectionView{Harness: model.HarnessMiniMax, Model: rawModel},
				Actual:         &model.HarnessSelectionView{Harness: model.HarnessMiniMax, Model: rawModel, VerificationStatus: model.VerifyStatusVerified},
			},
			Harnesses: []model.HarnessSummaryView{
				{
					ID:           "minimax",
					Name:         "MiniMax CLI",
					Installed:    true,
					Availability: model.AvailabilityAvailable,
					Policy:       model.DefaultHarnessPolicy("minimax"),
					Models: []model.EffectiveModelPermission{
						{HarnessID: "minimax", ModelID: rawModel, AllowUse: true, AllowAutonomous: true},
					},
				},
				{
					ID:           "codex",
					Name:         "Codex CLI",
					Installed:    false,
					Availability: model.AvailabilityUnreachable, // stale availability must not override Installed=false
					Policy:       model.DefaultHarnessPolicy("codex"),
					Models: []model.EffectiveModelPermission{
						{HarnessID: "codex", ModelID: "o4-mini", AllowUse: true},
					},
				},
				{
					ID:           "gemini",
					Name:         "Gemini CLI",
					Installed:    false,
					Availability: model.AvailabilityNotInstalled,
					Policy:       model.DefaultHarnessPolicy("gemini"),
				},
			},
		}, false)

		for _, want := range []string{
			`<div id="panel-settings-models" role="tabpanel" aria-labelledby="tab-settings-models" data-tab-panel="true">`,
			`<div id="panel-settings-appearance" role="tabpanel" aria-labelledby="tab-settings-appearance" data-tab-panel="true" hidden>`,
			`<div id="panel-settings-secrets" role="tabpanel" aria-labelledby="tab-settings-secrets" data-tab-panel="true" hidden>`,
			`<div id="panel-settings-history" role="tabpanel" aria-labelledby="tab-settings-history" data-tab-panel="true" hidden>`,
			`function syncTabListPanels(list)`,
			`function revealTabPanelForElement(el)`,
			`panel.hidden = !isActive;`,
			`<details class="uninstalled-harnesses" data-doro-details="uninstalled-harnesses" data-section="uninstalled-harnesses"><summary class="uninstalled-summary">未安装的底座 (2)</summary>`,
			`data-doro-model="m:custom_provider%3Amagpie:remote-magpie~group~deepseek-v4.1-flash:v:thinking"`,
			`title="m:custom_provider%3Amagpie:remote-magpie~group~deepseek-v4.1-flash:v:thinking">deepseek-v4.1-flash · thinking</code>`,
			`<input id="doro-set-model" type="text" name="model" value="m:custom_provider%3Amagpie:remote-magpie~group~deepseek-v4.1-flash:v:thinking" title="m:custom_provider%3Amagpie:remote-magpie~group~deepseek-v4.1-flash:v:thinking">`,
		} {
			if !strings.Contains(doc, want) {
				t.Fatalf("Settings HTML missing %q", want)
			}
		}
		// Ensure installed minimax harness appears BEFORE the collapsed uninstalled <details> section,
		// and uninstalled codex/gemini appear INSIDE it.
		minimaxPos := strings.Index(doc, `data-harness-id="minimax"`)
		detailsPos := strings.Index(doc, `<details class="uninstalled-harnesses"`)
		codexPos := strings.Index(doc, `data-harness-id="codex"`)
		if !(minimaxPos > 0 && detailsPos > minimaxPos && codexPos > detailsPos) {
			t.Fatalf("expected installed harness before collapsed uninstalled details and codex inside it; positions minimax=%d details=%d codex=%d", minimaxPos, detailsPos, codexPos)
		}
		if strings.Contains(doc, `<details open`) {
			t.Fatal("uninstalled CLIs <details> must be collapsed by default")
		}
		// Also verify an active effective (actual) harness stays visible even if Installed=false.
		if isUninstalledHarness(model.HarnessSummaryView{ID: "opencode", Installed: false}, "claude", "opencode") {
			t.Fatal("active effective actualHarness must not be classified as uninstalled")
		}
		if !isUninstalledHarness(model.HarnessSummaryView{ID: "codex", Installed: false, Availability: model.AvailabilityAvailable, Models: []model.EffectiveModelPermission{{ModelID: "o4-mini"}}}, "claude", "opencode") {
			t.Fatal("uninstalled non-active harness must be classified by !Installed regardless of stale availability/models")
		}
	})

	// P2-3: Adding a reminder clears the Schedule local draft & invalidates sidebar when
	// the draft matches what was submitted, while preserving newer in-flight typing.
	t.Run("P2_3_ScheduleReminderAddClearsDraftBadge", func(t *testing.T) {
		eng := newP215Engine(t, true, nil)
		st := NewState(eng)
		fakeWV := NewFakeWebViewBackend()
		st.SetWebViewBackend(fakeWV)
		defer st.Shutdown()

		var invalidations int
		st.Sidebar().SetInvalidateHook(func() { invalidations++ })

		if _, err := st.OpenSystemApp(SystemAppScheduleID); err != nil {
			t.Fatalf("OpenSystemApp schedule: %v", err)
		}
		bSched, ok := st.Sidebar().BindingFor(SystemAppScheduleID)
		if !ok {
			t.Fatal("missing binding for schedule app")
		}

		// Simulate typing into reminder form -> sets LocalDraft.
		draftMsg, _ := json.Marshal(SystemWebViewMessage{
			Kind:         "local_draft",
			ViewID:       bSched.ViewID,
			NavEpoch:     bSched.NavEpoch,
			Origin:       bSched.Origin,
			ChannelToken: bSched.ChannelToken,
			UserDraft:    `reminder-v1:{"text":"九点站会","unless_reply":""}`,
		})
		if _, err := st.SystemApps().HandleWebViewMessage(context.Background(), string(draftMsg)); err != nil {
			t.Fatalf("local_draft failed: %v", err)
		}
		if snap := st.Sidebar().Snapshot(); snap.ActivePanel == nil || snap.ActivePanel.LocalDraft == "" {
			t.Fatalf("expected non-empty LocalDraft while typing, got %+v", snap.ActivePanel)
		}

		// Submit reminder.add with matching submitted draft -> must succeed AND clear LocalDraft immediately!
		invBefore := invalidations
		params, _ := json.Marshal(map[string]string{"text": "九点站会", "when": "+30m"})
		addMsg, _ := json.Marshal(SystemWebViewMessage{
			Kind:         "action",
			ViewID:       bSched.ViewID,
			NavEpoch:     bSched.NavEpoch,
			Origin:       bSched.Origin,
			ChannelToken: bSched.ChannelToken,
			Action:       model.ActionReminderAdd,
			Params:       params,
			UserDraft:    `reminder-v1:{"text":"九点站会","unless_reply":""}`,
		})
		replyRaw, err := st.SystemApps().HandleWebViewMessage(context.Background(), string(addMsg))
		if err != nil {
			t.Fatalf("reminder.add failed: %v", err)
		}
		var rep SystemWebViewReply
		if err := json.Unmarshal([]byte(replyRaw), &rep); err != nil || !rep.OK {
			t.Fatalf("expected OK reply for reminder.add, got %+v (%v)", rep, err)
		}
		if snap := st.Sidebar().Snapshot(); snap.ActivePanel == nil || snap.ActivePanel.LocalDraft != "" {
			t.Fatalf("expected LocalDraft cleared after reminder.add, got %+v", snap.ActivePanel)
		}
		if invalidations <= invBefore {
			t.Fatal("expected sidebar invalidate hook to be called when clearing reminder draft")
		}

		// In-flight typing guard: if the user already typed newer draft content before
		// reminder.add finishes, the host must NOT wipe the newer LocalDraft.
		newerDraft := `reminder-v1:{"text":"十点复盘（新草稿）","unless_reply":""}`
		newerDraftMsg, _ := json.Marshal(SystemWebViewMessage{
			Kind:         "local_draft",
			ViewID:       bSched.ViewID,
			NavEpoch:     bSched.NavEpoch,
			Origin:       bSched.Origin,
			ChannelToken: bSched.ChannelToken,
			UserDraft:    newerDraft,
		})
		if _, err := st.SystemApps().HandleWebViewMessage(context.Background(), string(newerDraftMsg)); err != nil {
			t.Fatalf("newer local_draft failed: %v", err)
		}
		staleParams, _ := json.Marshal(map[string]string{"text": "旧提醒", "when": "+30m"})
		staleAddMsg, _ := json.Marshal(SystemWebViewMessage{
			Kind:         "action",
			ViewID:       bSched.ViewID,
			NavEpoch:     bSched.NavEpoch,
			Origin:       bSched.Origin,
			ChannelToken: bSched.ChannelToken,
			Action:       model.ActionReminderAdd,
			Params:       staleParams,
			UserDraft:    `reminder-v1:{"text":"旧提醒","unless_reply":""}`,
		})
		if _, err := st.SystemApps().HandleWebViewMessage(context.Background(), string(staleAddMsg)); err != nil {
			t.Fatalf("stale reminder.add failed: %v", err)
		}
		if snap := st.Sidebar().Snapshot(); snap.ActivePanel == nil || snap.ActivePanel.LocalDraft != newerDraft {
			t.Fatalf("newer in-flight LocalDraft must be preserved across reminder.add, got %+v", snap.ActivePanel)
		}

		// Also verify client JS snapshots submitted values, clears only matching inputs, and recomputes remaining draft.
		schedDoc := RenderSystemAppHTML(SystemAppScheduleID, SystemAppProjection{}, false)
		for _, want := range []string{
			`var isReminderAdd = action === "reminder.add";`,
			`var submittedDraftSnap = null;`,
			`var remainingDraft = serializeReminderDraft(targetForm);`,
			`invokeHost({ kind: "local_draft", user_draft: remainingDraft, scroll_y: window.scrollY || 0 });`,
			`var hostClearedDraft = Boolean(pendingReminderDraft && boot && boot.local_draft === pendingReminderDraft && nextBoot && !nextBoot.local_draft);`,
		} {
			if !strings.Contains(schedDoc, want) {
				t.Fatalf("Schedule HTML missing draft-clear JS hook %q", want)
			}
		}
	})

	// P2-4 & P2-7: Schedule & Memory tab semantics, deduplicated reminder controls,
	// and softened user-facing subtitles.
	t.Run("P2_4_And_P2_7_TabsDedupedReminderControlsAndCopyPolish", func(t *testing.T) {
		schedDoc := RenderSystemAppHTML(SystemAppScheduleID, SystemAppProjection{
			Reminders: []model.Reminder{
				{ID: "rem-a", Text: "喝水", FireAt: time.Now().Add(time.Hour), Status: model.ReminderActive},
				{ID: "rem-b", Text: "伸展", FireAt: time.Now().Add(2 * time.Hour), Status: model.ReminderPaused},
			},
		}, false)

		for _, want := range []string{
			`<button id="tab-schedule-reminders" type="button" role="tab" class="seg-tab" aria-selected="true" tabindex="0" aria-controls="panel-schedule-reminders"`,
			`<div id="panel-schedule-reminders" role="tabpanel" aria-labelledby="tab-schedule-reminders" data-section="reminders" data-tab-panel="true">`,
			`<div id="panel-schedule-reflex" role="tabpanel" aria-labelledby="tab-schedule-reflex" data-section="reflex-rules" data-tab-panel="true" hidden>`,
			`<div id="panel-schedule-candidates" role="tabpanel" aria-labelledby="tab-schedule-candidates" data-section="dream-candidates" data-tab-panel="true" hidden>`,
			`data-doro-switch-action="reminder.toggle"`,
			`data-doro-action="reminder.delete" data-doro-target="rem-a"`,
		} {
			if !strings.Contains(schedDoc, want) {
				t.Fatalf("Schedule HTML missing %q", want)
			}
		}
		for _, forbid := range []string{
			`data-doro-action="reminder.pause"`,
			`data-doro-action="reminder.resume"`,
			`Core 确定性生命循环`,
		} {
			if strings.Contains(schedDoc, forbid) {
				t.Fatalf("Schedule HTML should not contain %q", forbid)
			}
		}

		memDoc := RenderSystemAppHTML(SystemAppMemoryID, SystemAppProjection{}, false)
		for _, want := range []string{
			`<div id="panel-memory-agreements" role="tabpanel" aria-labelledby="tab-memory-agreements" data-section="agreements" data-tab-panel="true">`,
			`<div id="panel-memory-cognitions" role="tabpanel" aria-labelledby="tab-memory-cognitions" data-section="cognitions" data-tab-panel="true" hidden>`,
			`<div id="panel-memory-spine" role="tabpanel" aria-labelledby="tab-memory-spine" data-tab-panel="true" hidden>`,
			`按段历史 (0)`,
		} {
			if !strings.Contains(memDoc, want) {
				t.Fatalf("Memory HTML missing %q", want)
			}
		}
		if strings.Contains(memDoc, `按段历史 · DAG`) {
			t.Fatal("Memory tab should not expose internal DAG jargon")
		}

		setDoc := RenderSystemAppHTML(SystemAppSettingsID, SystemAppProjection{}, false)
		for _, forbid := range []string{
			`共用自描述配置服务与业务事件`,
			`无需 App Context、外部 Bridge 或模型推理`,
			`自描述配置项`,
		} {
			if strings.Contains(setDoc, forbid) {
				t.Fatalf("Settings HTML should not contain internal jargon %q", forbid)
			}
		}
	})
}
