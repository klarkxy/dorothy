package model

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func roundTripJSON[T any](t *testing.T, in T) T {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("json.Marshal(%T) failed: %v", in, err)
	}
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("json.Unmarshal(%T) failed: %v\njson=%s", in, err, string(b))
	}
	return out
}

func TestTypesRoundTripJSON(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 30, 0, 0, time.UTC)

	msg := HistoryMessage{
		ID:            "2026-12-17#001",
		Timestamp:     now,
		Speaker:       SpeakerMaster,
		Text:          "以后汇报进展都先给一句话结论。",
		ResultSummary: "saved agreement a1",
		SegmentID:     "seg-001",
	}
	if got := roundTripJSON(t, msg); !reflect.DeepEqual(got, msg) {
		t.Fatalf("HistoryMessage mismatch:\ngot  %+v\nwant %+v", got, msg)
	}

	hit := HistorySearchHit{
		MsgID:     "2026-12-17#001",
		Date:      "2026-12-17",
		Timestamp: now,
		Speaker:   SpeakerMaster,
		Text:      msg.Text,
		Snippet:   "先给一句话结论",
	}
	if got := roundTripJSON(t, hit); !reflect.DeepEqual(got, hit) {
		t.Fatalf("HistorySearchHit mismatch:\ngot  %+v\nwant %+v", got, hit)
	}

	agr := Agreement{
		ID:          "a1",
		Text:        "汇报进展先给一句话结论，再列最多三条要点",
		SourceMsgID: "2026-12-17#001",
		SourceQuote: msg.Text,
		CreatedAt:   now,
		UpdatedAt:   now,
		Active:      true,
	}
	if got := roundTripJSON(t, agr); !reflect.DeepEqual(got, agr) {
		t.Fatalf("Agreement mismatch:\ngot  %+v\nwant %+v", got, agr)
	}

	cog := Cognition{
		ID:          "c1",
		Text:        "主人写技术评审稿重视实测证据",
		Version:     2,
		Pinned:      true,
		Active:      true,
		CreatedAt:   now,
		ConfirmedAt: now.Add(time.Hour),
		UpdatedAt:   now.Add(time.Hour),
		History: []CognitionVersion{
			{Version: 1, Text: "主人重视实测证据", Reason: "initial", UpdatedAt: now, Source: "dream"},
			{Version: 2, Text: "主人写技术评审稿重视实测证据", Reason: "refined", UpdatedAt: now.Add(time.Hour), Source: "dream"},
		},
	}
	if got := roundTripJSON(t, cog); !reflect.DeepEqual(got, cog) {
		t.Fatalf("Cognition mismatch:\ngot  %+v\nwant %+v", got, cog)
	}

	dreamRes := DreamResult{
		Ops: []DreamOp{
			{Op: "confirm", ID: "c1", Reason: "reinforced"},
			{Op: "add", Text: "偏好简洁回复", Reason: "observed"},
		},
		AgreementNotes: "a2 might conflict with a1",
	}
	if got := roundTripJSON(t, dreamRes); !reflect.DeepEqual(got, dreamRes) {
		t.Fatalf("DreamResult mismatch:\ngot  %+v\nwant %+v", got, dreamRes)
	}

	dreamState := DreamState{
		LastDreamAt:           now,
		LastDreamHistoryMsgID: "2026-12-17#015",
		LastFailureAt:         now.Add(-time.Hour),
		CognitionStoreVersion: 7,
		PendingAgreementNotes: "check a2",
	}
	if got := roundTripJSON(t, dreamState); !reflect.DeepEqual(got, dreamState) {
		t.Fatalf("DreamState mismatch:\ngot  %+v\nwant %+v", got, dreamState)
	}

	rem := Reminder{
		ID:          "r1",
		Text:        "检查昨日构建日志",
		FireAt:      now.Add(2 * time.Hour),
		CronExpr:    "30 9 * * *",
		Status:      ReminderActive,
		CreatedAt:   now,
		LastFiredAt: now.Add(-24 * time.Hour),
		UpdatedAt:   now,
	}
	if got := roundTripJSON(t, rem); !reflect.DeepEqual(got, rem) {
		t.Fatalf("Reminder mismatch:\ngot  %+v\nwant %+v", got, rem)
	}
	if rem.Status.NaturalZH() != "进行中" {
		t.Fatalf("ReminderStatus.NaturalZH() = %q, want 进行中", rem.Status.NaturalZH())
	}

	qItem := QueueItem{
		ID:        "q-001",
		Kind:      QueueReminderFired,
		Status:    QueuePending,
		Payload:   `{"reminder_id":"r1"}`,
		RefID:     "r1",
		CreatedAt: now,
		UpdatedAt: now,
		Attempts:  1,
		LastError: "",
	}
	if got := roundTripJSON(t, qItem); !reflect.DeepEqual(got, qItem) {
		t.Fatalf("QueueItem mismatch:\ngot  %+v\nwant %+v", got, qItem)
	}

	seg := SegmentState{
		SegmentID:        "seg-002",
		ACPSessionID:     "acp-sess-abc",
		Harness:          HarnessClaude,
		Model:            "remote-magpie/group/deepseek-v4.1-flash[1m]",
		CreatedAt:        now,
		LastReplyAt:      now.Add(5 * time.Minute),
		TurnCount:        4,
		EstimatedTokens:  28672,
		HandoffSummary:   "## 当前目标与时间节点\n- 完成 Phase 1",
		LastHistoryMsgID: "2026-12-17#015",
		NeedsRotation:    true,
		RotationReason:   "external_memory_changed",
	}
	if got := roundTripJSON(t, seg); !reflect.DeepEqual(got, seg) {
		t.Fatalf("SegmentState mismatch:\ngot  %+v\nwant %+v", got, seg)
	}
}

func TestProtocolRoundTripJSON(t *testing.T) {
	now := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	pinned := true
	fireAt := now.Add(30 * time.Minute)

	cmd := Command{
		ID:       "cmd-1",
		Kind:     CmdAddReminder,
		Text:     "喝水",
		TargetID: "r1",
		Reason:   "manual",
		Pinned:   &pinned,
		FireAt:   &fireAt,
		CronExpr: "",
		Harness: &HarnessConfig{
			Kind:     HarnessCodex,
			Model:    "remote-magpie/group/deepseek-v4.1-flash",
			Effort:   "low",
			ExtraEnv: map[string]string{"FOO": "bar"},
		},
	}
	if got := roundTripJSON(t, cmd); !reflect.DeepEqual(got, cmd) {
		t.Fatalf("Command mismatch:\ngot  %+v\nwant %+v", got, cmd)
	}

	snap := StateSnapshot{
		Status: RuntimeStatus{
			Busy:             true,
			AgentConnected:   true,
			BrowserConnected: true,
			Harness:          HarnessClaude,
			Model:            "ds-flash",
			SegmentID:        "seg-1",
			ACPSessionID:     "sid-1",
			TurnCount:        3,
			EstimatedTokens:  10240,
			PendingQueue:     1,
			IPCAddr:          "127.0.0.1:54321",
		},
		Config: DefaultConfig("/tmp/dorothy"),
		Messages: []HistoryMessage{
			{ID: "2026-12-17#001", Timestamp: now, Speaker: SpeakerMaster, Text: "hi"},
		},
		Agreements: []Agreement{
			{ID: "a1", Text: "be concise", SourceMsgID: "2026-12-17#001", CreatedAt: now, UpdatedAt: now, Active: true},
		},
		Cognitions: []Cognition{
			{ID: "c1", Text: "prefers Go", Version: 1, Active: true, CreatedAt: now, ConfirmedAt: now, UpdatedAt: now},
		},
		Reminders: []Reminder{
			{ID: "r1", Text: "stretch", FireAt: fireAt, Status: ReminderActive, CreatedAt: now, UpdatedAt: now},
		},
		Dream:   DreamState{CognitionStoreVersion: 2},
		Segment: SegmentState{SegmentID: "seg-1", Harness: HarnessClaude, CreatedAt: now},
	}

	ev := Event{
		Kind:      EventSnapshot,
		Timestamp: now,
		Snapshot:  &snap,
		Turn: &TurnEvent{
			Type:       TurnEventToolStart,
			ToolCallID: "tc-1",
			ToolTitle:  "dorothy agreement add",
			ToolKind:   "bash",
			ToolStatus: "running",
		},
	}
	if got := roundTripJSON(t, ev); !reflect.DeepEqual(got, ev) {
		t.Fatalf("Event mismatch:\ngot  %+v\nwant %+v", got, ev)
	}

	ipcInfo := IPCInfo{Addr: "127.0.0.1:41234", Token: "secret-token", PID: 1234, StartedAt: now}
	if got := roundTripJSON(t, ipcInfo); !reflect.DeepEqual(got, ipcInfo) {
		t.Fatalf("IPCInfo mismatch:\ngot  %+v\nwant %+v", got, ipcInfo)
	}

	ipcErr := IPCError{Code: "invalid_source_msg", Error: "source_msg is not a verified master message"}
	if got := roundTripJSON(t, ipcErr); !reflect.DeepEqual(got, ipcErr) {
		t.Fatalf("IPCError mismatch:\ngot  %+v\nwant %+v", got, ipcErr)
	}

	agrReq := AgreementAddRequest{Text: "rule", SourceMsgID: "2026-12-17#001", SourceQuote: "quote"}
	if got := roundTripJSON(t, agrReq); !reflect.DeepEqual(got, agrReq) {
		t.Fatalf("AgreementAddRequest mismatch:\ngot  %+v\nwant %+v", got, agrReq)
	}

	cogAdd := CognitionAddRequest{Text: "fact", Reason: "reason", Pinned: true, Source: "cli"}
	if got := roundTripJSON(t, cogAdd); !reflect.DeepEqual(got, cogAdd) {
		t.Fatalf("CognitionAddRequest mismatch:\ngot  %+v\nwant %+v", got, cogAdd)
	}

	cogUpd := CognitionUpdateRequest{Text: "fact v2", Reason: "updated", Pinned: &pinned, Source: "ui"}
	if got := roundTripJSON(t, cogUpd); !reflect.DeepEqual(got, cogUpd) {
		t.Fatalf("CognitionUpdateRequest mismatch:\ngot  %+v\nwant %+v", got, cogUpd)
	}

	remReq := ReminderAddRequest{Text: "call", When: "+30s", FireAt: &fireAt, CronExpr: ""}
	if got := roundTripJSON(t, remReq); !reflect.DeepEqual(got, remReq) {
		t.Fatalf("ReminderAddRequest mismatch:\ngot  %+v\nwant %+v", got, remReq)
	}

	brReq := BrowserActionRequest{Action: "screenshot", Target: "e12", OutPath: "shot.png", FullPage: true, Scale: "css"}
	if got := roundTripJSON(t, brReq); !reflect.DeepEqual(got, brReq) {
		t.Fatalf("BrowserActionRequest mismatch:\ngot  %+v\nwant %+v", got, brReq)
	}

	brResp := BrowserActionResponse{OK: true, Action: "screenshot", URL: "https://example.com", Title: "Example", ScreenshotPath: "shot.png", Wrapped: true, Content: "<external-content-12345678>ok</external-content-12345678>"}
	if got := roundTripJSON(t, brResp); !reflect.DeepEqual(got, brResp) {
		t.Fatalf("BrowserActionResponse mismatch:\ngot  %+v\nwant %+v", got, brResp)
	}

	stResp := StatusResponse{
		Status:           snap.Status,
		Segment:          snap.Segment,
		Dream:            snap.Dream,
		ActiveAgreements: 1,
		ActiveCognitions: 1,
		ActiveReminders:  1,
	}
	if got := roundTripJSON(t, stResp); !reflect.DeepEqual(got, stResp) {
		t.Fatalf("StatusResponse mismatch:\ngot  %+v\nwant %+v", got, stResp)
	}

	rotReq := RotateRequest{Reason: "manual_test", Force: true}
	if got := roundTripJSON(t, rotReq); !reflect.DeepEqual(got, rotReq) {
		t.Fatalf("RotateRequest mismatch:\ngot  %+v\nwant %+v", got, rotReq)
	}

	dreamResp := DreamTriggerResponse{
		Triggered: true,
		Result:    &DreamResult{Ops: []DreamOp{{Op: "confirm", ID: "c1", Reason: "ok"}}},
		State:     DreamState{LastDreamAt: now, CognitionStoreVersion: 3},
	}
	if got := roundTripJSON(t, dreamResp); !reflect.DeepEqual(got, dreamResp) {
		t.Fatalf("DreamTriggerResponse mismatch:\ngot  %+v\nwant %+v", got, dreamResp)
	}
}

func TestConfigDefaultLoadSave(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")

	// 1. Missing file returns defaults with DataDir and WorkspaceDir populated.
	def, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig(missing) error: %v", err)
	}
	if def.DataDir != filepath.Clean(dir) {
		t.Fatalf("DataDir = %q, want %q", def.DataDir, filepath.Clean(dir))
	}
	if def.WorkspaceDir != filepath.Join(dir, "workspace") {
		t.Fatalf("WorkspaceDir = %q, want %q", def.WorkspaceDir, filepath.Join(dir, "workspace"))
	}
	if def.Harness.Kind != HarnessClaude || !def.Browser.PreferChrome || def.Browser.Headless {
		t.Fatalf("unexpected defaults: %+v", def)
	}
	if def.Rotation.MaxTokens != 120000 || def.Rotation.MaxTurns != 24 || def.Rotation.IdleMinutes != 120 || def.Rotation.IdleMinTokens != 16000 || def.Rotation.RecentTurns != 4 {
		t.Fatalf("unexpected rotation defaults: %+v", def.Rotation)
	}
	if !def.Dream.Enabled || def.Dream.IntervalHours != 24 || def.Dream.IdleMinutes != 30 || def.IdleReapMinutes != 15 {
		t.Fatalf("unexpected dream/reap defaults: %+v", def)
	}

	// 2. Partial JSON preserves unspecified defaults.
	partial := `{
  "harness": {
    "kind": "codex",
    "model": "remote-magpie/group/deepseek-v4.1-flash"
  },
  "browser": {
    "headless": true
  },
  "rotation": {
    "max_turns": 12
  }
}`
	if err := os.WriteFile(cfgPath, []byte(partial), 0o644); err != nil {
		t.Fatalf("write partial config: %v", err)
	}
	loaded, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig(partial) error: %v", err)
	}
	if loaded.Harness.Kind != HarnessCodex || loaded.Harness.Model != "remote-magpie/group/deepseek-v4.1-flash" || loaded.Harness.Effort != "low" {
		t.Fatalf("harness merge failed: %+v", loaded.Harness)
	}
	if !loaded.Browser.PreferChrome || !loaded.Browser.Headless {
		t.Fatalf("browser merge failed: %+v", loaded.Browser)
	}
	if loaded.Rotation.MaxTurns != 12 || loaded.Rotation.MaxTokens != 120000 || loaded.Rotation.RecentTurns != 4 {
		t.Fatalf("rotation merge failed: %+v", loaded.Rotation)
	}
	if !loaded.Dream.Enabled || loaded.Dream.IntervalHours != 24 {
		t.Fatalf("dream defaults lost: %+v", loaded.Dream)
	}

	// 3. SaveConfig round-trips and supports atomic overwrite.
	loaded.Harness.ExtraEnv = map[string]string{"MAGPIE_URL": "http://127.0.0.1:3425"}
	loaded.IdleReapMinutes = 30
	if err := SaveConfig(cfgPath, loaded); err != nil {
		t.Fatalf("SaveConfig error: %v", err)
	}
	reloaded, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig(reloaded) error: %v", err)
	}
	if !reflect.DeepEqual(reloaded, loaded) {
		t.Fatalf("SaveConfig/LoadConfig mismatch:\ngot  %+v\nwant %+v", reloaded, loaded)
	}
}

func TestCustomAgentAndDiscoveredAgentRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")

	def := DefaultConfig(dir)
	if def.Theme != "system" {
		t.Fatalf("DefaultConfig Theme = %q, want system", def.Theme)
	}

	def.Theme = "dark"
	def.Harness.Kind = HarnessGemini
	def.CustomAgents = []CustomAgentConfig{
		{
			ID:      "my-acp",
			Name:    "My Custom ACP",
			Command: "/usr/local/bin/my-acp",
			Args:    []string{"--acp", "--stdio"},
			Env:     map[string]string{"MY_FLAG": "1"},
		},
	}
	if err := SaveConfig(cfgPath, def); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	loaded, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !reflect.DeepEqual(loaded, def) {
		t.Fatalf("CustomAgents/Theme config round-trip mismatch:\ngot  %+v\nwant %+v", loaded, def)
	}

	agent := DiscoveredAgent{
		ID:            "opencode",
		Name:          "OpenCode",
		Command:       "opencode",
		Args:          []string{"acp"},
		Installed:     true,
		BinaryPath:    "/usr/local/bin/opencode",
		Custom:        false,
		Models:        []ModelOption{{ID: "default", Name: "CLI 默认"}, {ID: "gpt-5", Name: "GPT-5", Description: "Flagship", Efforts: []string{"low", "high"}}},
		Efforts:       []string{"low", "medium", "high"},
		CurrentModel:  "gpt-5",
		CurrentEffort: "medium",
		Modes:         []string{"default", "auto"},
		Probed:        true,
		Probing:       false,
		ProbeError:    "",
	}
	if got := roundTripJSON(t, agent); !reflect.DeepEqual(got, agent) {
		t.Fatalf("DiscoveredAgent mismatch:\ngot  %+v\nwant %+v", got, agent)
	}

	cmdAdd := Command{
		ID:          "cmd-add-agent",
		Kind:        CmdAddCustomAgent,
		CustomAgent: &def.CustomAgents[0],
	}
	if got := roundTripJSON(t, cmdAdd); !reflect.DeepEqual(got, cmdAdd) {
		t.Fatalf("CmdAddCustomAgent mismatch:\ngot  %+v\nwant %+v", got, cmdAdd)
	}

	cmdProbe := Command{
		Kind:     CmdProbeAgent,
		TargetID: "opencode",
	}
	if got := roundTripJSON(t, cmdProbe); !reflect.DeepEqual(got, cmdProbe) {
		t.Fatalf("CmdProbeAgent mismatch:\ngot  %+v\nwant %+v", got, cmdProbe)
	}

	cmdRemove := Command{
		Kind:     CmdRemoveCustomAgent,
		TargetID: "my-acp",
	}
	if got := roundTripJSON(t, cmdRemove); !reflect.DeepEqual(got, cmdRemove) {
		t.Fatalf("CmdRemoveCustomAgent mismatch:\ngot  %+v\nwant %+v", got, cmdRemove)
	}

	ev := Event{
		Kind:      EventAgentsUpdated,
		Timestamp: now,
		Agents:    []DiscoveredAgent{agent},
	}
	if got := roundTripJSON(t, ev); !reflect.DeepEqual(got, ev) {
		t.Fatalf("EventAgentsUpdated mismatch:\ngot  %+v\nwant %+v", got, ev)
	}
}

func TestConfigV2SettingsDefaultsAndExplicitFalse(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")

	// 1. Legacy config JSON without v2 fields inherits true/default values.
	legacy := `{"theme":"dark","harness":{"kind":"claude"}}`
	if err := os.WriteFile(cfgPath, []byte(legacy), 0o644); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}
	loaded, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig(legacy): %v", err)
	}
	if loaded.Address != DefaultAddress || loaded.FontSize != DefaultFontSize || loaded.FontFamily != "" {
		t.Fatalf("unexpected v2 defaults from legacy config: %+v", loaded)
	}
	if !loaded.ShowThought || !loaded.SystemNotifications || !loaded.EnableDeepUI {
		t.Fatalf("expected omitted bool settings to default true: %+v", loaded)
	}

	// 2. Explicit false values, clamping, and rune truncation survive SaveConfig/LoadConfig.
	longAddr := "  " + "超长称呼测试一二三四五六七八九十超长称呼测试一二三四五六七八九十超长称呼测试一二三四五六七八九十" + "  "
	explicit := `{
  "address": "` + longAddr + `",
  "font_size": 24,
  "font_family": "  LXGW WenKai  ",
  "show_thought": false,
  "system_notifications": false,
  "enable_deep_ui": false
}`
	if err := os.WriteFile(cfgPath, []byte(explicit), 0o644); err != nil {
		t.Fatalf("write explicit config: %v", err)
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig(explicit): %v", err)
	}
	if len([]rune(cfg.Address)) != maxAddressRunes {
		t.Fatalf("expected Address truncated to %d runes, got %d (%q)", maxAddressRunes, len([]rune(cfg.Address)), cfg.Address)
	}
	if cfg.FontSize != MaxFontSize {
		t.Fatalf("expected FontSize clamped to %d, got %d", MaxFontSize, cfg.FontSize)
	}
	if cfg.FontFamily != "LXGW WenKai" {
		t.Fatalf("expected trimmed FontFamily, got %q", cfg.FontFamily)
	}
	if cfg.ShowThought || cfg.SystemNotifications || cfg.EnableDeepUI {
		t.Fatalf("expected explicit false settings preserved: %+v", cfg)
	}

	// Save and reload must keep explicit false (no omitempty clobbering).
	cfg.FontSize = 9 // below MinFontSize -> clamped to 12 on reload
	if err := SaveConfig(cfgPath, cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	reloaded, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig(reloaded): %v", err)
	}
	if reloaded.FontSize != MinFontSize {
		t.Fatalf("expected FontSize clamped to %d, got %d", MinFontSize, reloaded.FontSize)
	}
	if reloaded.ShowThought || reloaded.SystemNotifications || reloaded.EnableDeepUI {
		t.Fatalf("explicit false lost after SaveConfig/LoadConfig: %+v", reloaded)
	}
}

func TestRichHistoryMessageAndTurnPlanRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)

	msg := HistoryMessage{
		ID:             "2026-12-17#010",
		Timestamp:      now,
		Speaker:        SpeakerDot,
		Text:           "完成检查。",
		ResultSummary:  "tools: dorothy status",
		SegmentID:      "seg-002",
		Kind:           MessageKindChat,
		Thought:        "先看状态再回答",
		ThoughtSeconds: 3,
		Tools: []ToolStep{
			{
				ID:         "tc-1",
				Title:      "dorothy status",
				Kind:       "execute",
				Status:     "completed",
				Input:      `{"cmd":"dorothy status"}`,
				Output:     "ok",
				StartedAt:  now,
				FinishedAt: now.Add(2 * time.Second),
			},
		},
	}
	if got := roundTripJSON(t, msg); !reflect.DeepEqual(got, msg) {
		t.Fatalf("rich HistoryMessage mismatch:\ngot  %+v\nwant %+v", got, msg)
	}

	planEv := Event{
		Kind:      EventTurnPlan,
		Timestamp: now,
		Turn: &TurnEvent{
			Type:       TurnEventPlan,
			ToolInput:  `{"a":1}`,
			ToolOutput: "done",
			Plan: []PlanEntry{
				{Content: "Read config", Priority: "high", Status: "completed"},
				{Content: "Run tests", Priority: "medium", Status: "in_progress"},
			},
		},
	}
	if got := roundTripJSON(t, planEv); !reflect.DeepEqual(got, planEv) {
		t.Fatalf("EventTurnPlan mismatch:\ngot  %+v\nwant %+v", got, planEv)
	}
}

func TestConfigPersonaNormalizeAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")

	if got := NormalizePersona("  \n\t  "); got != "" {
		t.Fatalf("expected blank persona normalized to empty, got %q", got)
	}
	oversized := "  " + strings.Repeat("桃", MaxPersonaRunes+50) + "  "
	norm := NormalizePersona(oversized)
	if len([]rune(norm)) != MaxPersonaRunes {
		t.Fatalf("expected persona truncated to %d runes, got %d", MaxPersonaRunes, len([]rune(norm)))
	}

	cfg := DefaultConfig(dir)
	cfg.Persona = "你是桃乐丝，偏爱简洁利落的汇报。"
	if err := SaveConfig(cfgPath, cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	loaded, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if loaded.Persona != cfg.Persona {
		t.Fatalf("Persona round-trip mismatch: got %q want %q", loaded.Persona, cfg.Persona)
	}
}

func TestLocalOwnerTokenIsNotInherited(t *testing.T) {
	got := WithoutLocalOwnerToken([]string{"DOROTHY_TOKEN=agent", "DOROTHY_OWNER_TOKEN=a", "dorothy_owner_token=b"})
	if len(got) != 1 || got[0] != "DOROTHY_TOKEN=agent" {
		t.Fatalf("child environment contains unexpected entries: %v", got)
	}
}

func TestAgentsDirHelper(t *testing.T) {
	if got := AgentsDir(""); got != "" {
		t.Fatalf("AgentsDir(\"\") = %q, want empty", got)
	}
	if got := AgentsDir("   "); got != "" {
		t.Fatalf("AgentsDir(spaces) = %q, want empty", got)
	}
	dir := t.TempDir()
	want := filepath.Join(filepath.Clean(dir), "agents")
	if got := AgentsDir(dir); got != want {
		t.Fatalf("AgentsDir(%q) = %q, want %q", dir, got, want)
	}
	cfg := DefaultConfig(dir)
	if got := cfg.AgentsDir(); got != want {
		t.Fatalf("cfg.AgentsDir() = %q, want %q", got, want)
	}
}
