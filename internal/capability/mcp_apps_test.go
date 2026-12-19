package capability

import (
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"dorothy/internal/model"
)

func TestValidateMCPAppResourceURI(t *testing.T) {
	validCases := []string{
		"ui://github/pr-view",
		"UI://GitHub-Panel/v1/view.html?tab=diff",
	}
	for _, raw := range validCases {
		got, err := ValidateMCPAppResourceURI(raw)
		if err != nil {
			t.Fatalf("expected valid ui:// URI %q, got err=%v", raw, err)
		}
		if !strings.HasPrefix(got, "ui://") {
			t.Fatalf("expected canonical lowercase ui:// prefix, got %q", got)
		}
	}

	invalidCases := []string{
		"",
		"https://example.com/app.html",
		"http://localhost:8080/app.html",
		"dorothy-app://sample-settings",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"data:text/html,<h1>x</h1>",
		"ui://user:pass@host/app",
		"ui:///no-host",
		"ui://panel/../../secret",
		"ui://panel/app\r\ninject",
	}
	for _, raw := range invalidCases {
		if got, err := ValidateMCPAppResourceURI(raw); err == nil {
			t.Fatalf("expected invalid URI %q rejected, got %q", raw, got)
		}
	}
}

func TestExtractMCPToolUIMetadata(t *testing.T) {
	uri, vis := extractMCPToolUIMetadata(mcp.Meta{
		"ui": map[string]any{
			"resourceUri": "ui://writer/editor",
			"visibility":  []any{"model", "app", "invalid_vis"},
		},
	})
	if uri != "ui://writer/editor" || len(vis) != 2 {
		t.Fatalf("unexpected spec metadata extraction: uri=%q vis=%v", uri, vis)
	}

	uri2, _ := extractMCPToolUIMetadata(mcp.Meta{
		"ui/resourceUri": "ui://legacy/card",
	})
	if uri2 != "ui://legacy/card" {
		t.Fatalf("expected flat ui/resourceUri fallback, got %q", uri2)
	}

	// Non-ui:// scheme in _meta must be dropped cleanly.
	uri3, _ := extractMCPToolUIMetadata(mcp.Meta{
		"ui": map[string]any{"resourceUri": "dorothy-app://settings"},
	})
	if uri3 != "" {
		t.Fatalf("expected invalid scheme dropped from _meta, got %q", uri3)
	}
}

func TestIsAllowedMCPAppMIMEType(t *testing.T) {
	for _, ok := range []string{"", "text/html", "text/html;profile=mcp-app", "text/html; charset=utf-8; profile=mcp-app"} {
		if !isAllowedMCPAppMIMEType(ok) {
			t.Fatalf("expected MIME %q allowed", ok)
		}
	}
	for _, bad := range []string{"application/javascript", "application/octet-stream", "text/plain", "text/html;profile=other", "image/png"} {
		if isAllowedMCPAppMIMEType(bad) {
			t.Fatalf("expected MIME %q rejected", bad)
		}
	}
}

func TestReadMCPAppResourceBlobAndErrorGuards(t *testing.T) {
	ctx := context.Background()
	mgr := NewManager(ManagerOptions{})
	defer func() { _ = mgr.Close() }()

	// Non-MCP connection rejected.
	if _, err := mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:     "ext-only",
		Kind:     model.CapabilityKindExternalPage,
		Endpoint: "https://example.invalid",
		Enabled:  true,
	}); err != nil {
		t.Fatalf("register ext-only: %v", err)
	}
	if _, err := mgr.ReadMCPAppResource(ctx, "ext-only", "ui://x/y"); err == nil || err.Code != "unsupported_kind" {
		t.Fatalf("expected unsupported_kind, got %+v", err)
	}

	// Valid UTF-8 blob HTML resource succeeds.
	mgr.RegisterInMemoryTransport("blob-mcp", func(ctx context.Context) (mcp.Transport, error) {
		srv := mcp.NewServer(&mcp.Implementation{Name: "blob-srv", Version: "1.0.0"}, nil)
		srv.AddResource(&mcp.Resource{
			URI:      "ui://blob-srv/view",
			Name:     "Blob View",
			MIMEType: "text/html;profile=mcp-app",
		}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{
				Contents: []*mcp.ResourceContents{
					{
						URI:      req.Params.URI,
						MIMEType: "text/html;profile=mcp-app",
						Blob:     []byte("<html><body>blob html</body></html>"),
					},
				},
			}, nil
		})
		cTr, sTr := mcp.NewInMemoryTransports()
		ss, err := srv.Connect(ctx, sTr, nil)
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = ss.Close() })
		return cTr, nil
	})
	if _, err := mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "blob-mcp",
		Kind:      model.CapabilityKindMCP,
		Transport: "in_memory",
		Enabled:   true,
	}); err != nil {
		t.Fatalf("register blob-mcp: %v", err)
	}
	res, rErr := mgr.ReadMCPAppResource(ctx, "blob-mcp", "ui://blob-srv/view")
	if rErr != nil {
		t.Fatalf("ReadMCPAppResource blob failed: %v", rErr)
	}
	if !strings.Contains(res.HTML, "blob html") || res.Digest == "" {
		t.Fatalf("unexpected blob resource result: %+v", res)
	}
}
