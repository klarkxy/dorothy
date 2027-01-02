package core

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"dorothy/internal/browser"
	"dorothy/internal/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestP404_CoreBrowserActionAntiSpoofAndBoundaryCodes verifies that Core rejects
// non-owner callers attempting to spoof caller_controller="master" and surfaces
// P4-04 boundary error codes (master_in_control, control_version_conflict) cleanly over HTTP IPC.
func TestP404_CoreBrowserActionAntiSpoofAndBoundaryCodes(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	srv := mcp.NewServer(&mcp.Implementation{Name: "core-test-pw", Version: "1.0.0"}, nil)
	for _, tool := range []string{"browser_navigate", "browser_click", "browser_snapshot"} {
		toolName := tool
		srv.AddTool(&mcp.Tool{
			Name:        toolName,
			InputSchema: map[string]any{"type": "object"},
		}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "- Page URL: https://work.example/app\n- Page Title: Work App"}},
			}, nil
		})
	}
	br := browser.NewManagerWithTransport(browser.ManagerOptions{
		DataDir: dir,
	}, func(ctx context.Context) (mcp.Transport, error) {
		cTr, sTr := mcp.NewInMemoryTransports()
		if _, err := srv.Connect(ctx, sTr, nil); err != nil {
			return nil, err
		}
		return cTr, nil
	})

	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newFakeACPFactory().New,
		Browser:        br,
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	info := eng.IPCInfo()
	mainGrant, gErr := eng.Auth().IssueSegmentAttempt("seg-main", "att-1", model.DefaultSegmentScope(model.SegmentRoleMain, "", ""))
	if gErr != nil {
		t.Fatalf("IssueSegmentAttempt: %v", gErr)
	}

	// Master takes over tab-0.
	taken, err := br.TakeoverControl("tab-0", "master typing credentials")
	if err != nil {
		t.Fatalf("TakeoverControl: %v", err)
	}

	// 1. Segment attempting to spoof caller_controller="master" MUST get 403 identity_spoof_rejected!
	resp, body := ipcDoWithToken(t, info.Addr, mainGrant.Token, http.MethodPost, "/v1/browser/action", model.BrowserActionRequest{
		Action:           "click",
		Target:           "btn-submit",
		CallerController: "master",
	}, nil)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "identity_spoof_rejected") {
		t.Fatalf("expected 403 identity_spoof_rejected for spoofed caller_controller, got status=%d body=%s", resp.StatusCode, string(body))
	}

	// 2. Normal segment click during master takeover gets 403 master_in_control!
	resp, body = ipcDoWithToken(t, info.Addr, mainGrant.Token, http.MethodPost, "/v1/browser/action", model.BrowserActionRequest{
		Action: "click",
		Target: "btn-submit",
	}, nil)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "master_in_control") {
		t.Fatalf("expected 403 master_in_control, got status=%d body=%s", resp.StatusCode, string(body))
	}

	// 3. Stale ExpectedVersion gets 409 control_version_conflict!
	resp, body = ipcDoWithToken(t, info.Addr, mainGrant.Token, http.MethodPost, "/v1/browser/action", model.BrowserActionRequest{
		Action:          "click",
		Target:          "btn-submit",
		ExpectedVersion: taken.ControlVersion - 1,
	}, nil)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "control_version_conflict") {
		t.Fatalf("expected 409 control_version_conflict, got status=%d body=%s", resp.StatusCode, string(body))
	}
}
