package acpclient

import (
	"context"
	"errors"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"dorothy/internal/model"
)

func TestRecordAppliedModelFallback_CatalogAware(t *testing.T) {
	c := NewClient()
	c.setSessionMetadata(ProbeResult{
		CurrentModel: "default-model",
		Models: []model.ModelOption{
			{ID: "default-model"},
			{ID: "pro-model"},
		},
	})

	// Advertised model updates CurrentModel when agent returns empty payload.
	c.recordAppliedModelFallback("pro-model")
	if got := c.SessionMetadata().CurrentModel; got != "pro-model" {
		t.Fatalf("CurrentModel = %q, want pro-model", got)
	}

	// Unadvertised model clears CurrentModel so restrictive policy sees unverified instead of stale default.
	c.recordAppliedModelFallback("unknown-model")
	if got := c.SessionMetadata().CurrentModel; got != "" {
		t.Fatalf("CurrentModel = %q, want empty for unadvertised model", got)
	}

	// Empty catalog falls back to requested model.
	c2 := NewClient()
	c2.setSessionMetadata(ProbeResult{CurrentModel: "default-model"})
	c2.recordAppliedModelFallback("custom-model")
	if got := c2.SessionMetadata().CurrentModel; got != "custom-model" {
		t.Fatalf("CurrentModel = %q, want custom-model when catalog is empty", got)
	}
}

func TestApplySessionOptions_CancelledContextReturnsModelApplyFailed(t *testing.T) {
	c := NewClient()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := c.applySessionOptions(ctx, nil, acp.SessionId("sess-1"), HarnessProfile{}, ProbeResult{}, "pro-model", "")
	if !errors.Is(err, ErrModelApplyFailed) {
		t.Fatalf("applySessionOptions on cancelled ctx = %v, want ErrModelApplyFailed", err)
	}
}
