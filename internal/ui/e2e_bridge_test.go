//go:build e2e

package ui

import (
	"strings"
	"testing"
	"time"
)

func TestE2EBridgeTimeoutAndShutdownUnblock(t *testing.T) {
	if got := e2eOpTimeout(0); got != defaultE2EBridgeOpTimeout {
		t.Fatalf("default timeout mismatch: got %v want %v", got, defaultE2EBridgeOpTimeout)
	}
	if got := e2eOpTimeout(999999); got != maxE2EBridgeOpTimeout {
		t.Fatalf("clamped timeout mismatch: got %v want %v", got, maxE2EBridgeOpTimeout)
	}

	// Blocking operation must time out cleanly instead of hanging the connection.
	stopCh := make(chan struct{})
	blockCh := make(chan struct{})
	defer close(blockCh)
	_, err := runE2EWithTimeout(25*time.Millisecond, stopCh, func() (string, error) {
		<-blockCh
		return "never", nil
	})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error for blocked eval/capture, got %v", err)
	}

	// Closing stopCh must immediately abort an in-flight operation.
	stopCh2 := make(chan struct{})
	close(stopCh2)
	_, err = runE2EWithTimeout(5*time.Second, stopCh2, func() (string, error) {
		<-blockCh
		return "never", nil
	})
	if err == nil || !strings.Contains(err.Error(), "shutting down") {
		t.Fatalf("expected shutdown error when stopCh is closed, got %v", err)
	}
}
