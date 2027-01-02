package ui_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"dorothy/internal/core"
	"dorothy/internal/model"
	"dorothy/internal/ui"
)

func waitCond(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestRemoteBridgeAttachStreamDetachAndDraftIsolation(t *testing.T) {
	dir := t.TempDir()
	ownerTok := strings.Repeat("a", 64)
	eng, _, err := core.StartLocal(t.Context(), core.LocalOptions{
		DataDir:    dir,
		Standalone: true,
		OwnerToken: ownerTok,
	})
	if err != nil {
		t.Fatalf("StartLocal: %v", err)
	}
	defer func() { _ = eng.Close() }()

	rbA, err := ui.NewRemoteBridge(t.Context(), ui.RemoteBridgeOptions{
		DataDir:  dir,
		Addr:     eng.IPCInfo().Addr,
		Token:    ownerTok,
		ClientID: "desktop-A",
		Kind:     model.ClientKindDesktop,
	})
	if err != nil {
		t.Fatalf("NewRemoteBridge A: %v", err)
	}
	defer func() { _ = rbA.Close() }()

	rbB, err := ui.NewRemoteBridge(t.Context(), ui.RemoteBridgeOptions{
		DataDir:  dir,
		Addr:     eng.IPCInfo().Addr,
		Token:    ownerTok,
		ClientID: "desktop-B",
		Kind:     model.ClientKindDesktop,
	})
	if err != nil {
		t.Fatalf("NewRemoteBridge B: %v", err)
	}
	defer func() { _ = rbB.Close() }()

	stA := ui.NewState(rbA)
	stB := ui.NewState(rbB)

	// Client-local drafts, selections, and overlays must stay isolated per client (V2-47, V2-48).
	stA.SetChatDraft("draft in window A")
	stA.SetLocalSelection("paragraph-2-selection-A")
	stA.SetOverlay(ui.OverlaySettings)

	stB.SetChatDraft("different draft in window B")
	stB.SetLocalSelection("task-card-selection-B")
	stB.SetOverlay(ui.OverlayReminders)

	chA, unsubA := rbA.Subscribe()
	defer unsubA()
	chB, unsubB := rbB.Subscribe()
	defer unsubB()

	go func() {
		for ev := range chA {
			if stA.ApplyEvent(ev) {
				stA.Hydrate(rbA.Snapshot())
			}
		}
	}()
	go func() {
		for ev := range chB {
			if stB.ApplyEvent(ev) {
				stB.Hydrate(rbB.Snapshot())
			}
		}
	}()

	// Send one message with a fixed RequestID twice (simulated retry) -> must appear strictly once on both clients.
	cmd := model.Command{
		ClientID:  "desktop-A",
		RequestID: "ui-send-1",
		Kind:      model.CmdSendMessage,
		Text:      "Shared conversation message",
	}
	if err := rbA.Send(cmd); err != nil {
		t.Fatalf("Send 1: %v", err)
	}
	if err := rbA.Send(cmd); err != nil {
		t.Fatalf("Send 2 (idempotent retry): %v", err)
	}

	waitCond(t, 3*time.Second, "both clients receive shared message", func() bool {
		return len(stA.Messages()) == 1 && len(stB.Messages()) == 1
	})

	// Advance main branch head (D163) -> both clients follow atomically without clobbering drafts/selections.
	if _, _, err := eng.AdvanceBranchHead(model.BranchAdvanceRequest{
		BranchRef:             "main",
		NewSegmentID:          "seg-head-2",
		Reason:                "human_preempt",
		DemoteOldToBackground: true,
	}); err != nil {
		t.Fatalf("AdvanceBranchHead: %v", err)
	}

	waitCond(t, 3*time.Second, "both clients follow new head segment", func() bool {
		return stA.SegmentID() == "seg-head-2" && stB.SegmentID() == "seg-head-2"
	})

	// Gemini #2 regression: default RemoteBridge SSE stream (no explicit BranchRef filter)
	// MUST receive workspace branch/task events (branch/ws-NNN), not drop them with ?branch=main.
	wsDir := t.TempDir()
	ws, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: wsDir, Name: "demo-ws"})
	if err != nil {
		t.Fatalf("ResolveOrCreateWorkspace: %v", err)
	}
	if _, _, err := eng.AdvanceBranchHead(model.BranchAdvanceRequest{
		BranchRef:    ws.DefaultBranch,
		NewSegmentID: "seg-ws-1",
		WorkspaceID:  ws.ID,
		Reason:       "ws_branch_update",
	}); err != nil {
		t.Fatalf("AdvanceBranchHead ws: %v", err)
	}
	waitCond(t, 3*time.Second, "default RemoteBridge receives workspace branch event", func() bool {
		for _, br := range stA.Branches() {
			if br.Ref == ws.DefaultBranch && br.HeadSegmentID == "seg-ws-1" {
				return true
			}
		}
		return false
	})

	// Force full snapshot refresh on both clients; verify local drafts, selections, and overlays survive intact.
	stA.Hydrate(rbA.Snapshot())
	stB.Hydrate(rbB.Snapshot())

	if stA.ChatDraft() != "draft in window A" || stA.LocalSelection() != "paragraph-2-selection-A" || stA.ActiveOverlay() != ui.OverlaySettings {
		t.Fatalf("Client A local state clobbered: draft=%q sel=%q overlay=%q", stA.ChatDraft(), stA.LocalSelection(), stA.ActiveOverlay())
	}
	if stB.ChatDraft() != "different draft in window B" || stB.LocalSelection() != "task-card-selection-B" || stB.ActiveOverlay() != ui.OverlayReminders {
		t.Fatalf("Client B local state clobbered: draft=%q sel=%q overlay=%q", stB.ChatDraft(), stB.LocalSelection(), stB.ActiveOverlay())
	}
	if len(stA.Messages()) != 1 || len(stB.Messages()) != 1 {
		t.Fatalf("duplicate messages observed: A=%d B=%d", len(stA.Messages()), len(stB.Messages()))
	}

	// Closing RemoteBridge A detaches ONLY desktop-A (zero ghost client left behind); Core and desktop-B keep running!
	if err := rbA.Close(); err != nil {
		t.Fatalf("Close rbA: %v", err)
	}
	for _, cl := range eng.ListClients() {
		if cl.ClientID == "desktop-A" {
			t.Fatalf("desktop-A left a ghost entry after Close(): %+v", cl)
		}
	}
	select {
	case <-eng.Done():
		t.Fatal("closing RemoteBridge A unexpectedly stopped Core")
	default:
	}

	if err := rbB.Send(model.Command{
		ClientID:  "desktop-B",
		RequestID: "ui-send-2",
		Kind:      model.CmdSendMessage,
		Text:      "After A detached",
	}); err != nil {
		t.Fatalf("rbB Send after rbA detach: %v", err)
	}
	waitCond(t, 3*time.Second, "client B receives second message", func() bool {
		return len(stB.Messages()) == 2
	})
}

func TestRemoteBridgeCoreStopOfflineAndRestartReconnect(t *testing.T) {
	dir := t.TempDir()
	eng1, _, err := core.StartLocal(context.Background(), core.LocalOptions{
		DataDir: dir,
	})
	if err != nil {
		t.Fatalf("StartLocal 1: %v", err)
	}
	firstInstance := eng1.InstanceID()

	// Advance eng1's event cursor well beyond eng2's starting cursor to verify
	// cursor resets downwards on Core restart (Fix 5 regression).
	for i := 0; i < 15; i++ {
		_ = eng1.Send(model.Command{Kind: model.CmdRequestSnapshot})
	}

	rb, err := ui.NewRemoteBridge(t.Context(), ui.RemoteBridgeOptions{
		DataDir:           dir,
		ClientID:          "desktop-reconnect",
		Kind:              model.ClientKindDesktop,
		ReconnectInterval: 50 * time.Millisecond,
	})
	if err != nil {
		_ = eng1.Close()
		t.Fatalf("NewRemoteBridge: %v", err)
	}
	defer func() { _ = rb.Close() }()

	st := ui.NewState(rb)
	st.SetChatDraft("preserve me across core restart")
	if rb.LastEventSeq() < 15 || st.LastEventSeq() < 15 {
		t.Fatalf("expected high initial cursor >= 15, got bridge=%d state=%d", rb.LastEventSeq(), st.LastEventSeq())
	}

	evCh, unsub := rb.Subscribe()
	defer unsub()
	go func() {
		for ev := range evCh {
			if st.ApplyEvent(ev) {
				st.Hydrate(rb.Snapshot())
			}
		}
	}()

	// Stop Core -> bridge enters offline state without losing local draft.
	if err := eng1.Close(); err != nil {
		t.Fatalf("Close eng1: %v", err)
	}
	waitCond(t, 3*time.Second, "bridge reports offline", func() bool {
		return !rb.Connected() && st.CoreOffline() && strings.HasPrefix(st.ErrorBanner(), "core_offline:")
	})
	if st.ChatDraft() != "preserve me across core restart" {
		t.Fatalf("draft lost during Core offline: %q", st.ChatDraft())
	}

	// Restart Core on the same data directory -> bridge rediscovers new port & new InstanceID
	// and resets its cursor downwards so low-seq events from eng2 are NOT dropped.
	eng2, _, err := core.StartLocal(context.Background(), core.LocalOptions{
		DataDir: dir,
	})
	if err != nil {
		t.Fatalf("StartLocal 2: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	waitCond(t, 4*time.Second, "bridge reconnects to restarted Core", func() bool {
		return rb.Connected() && rb.InstanceID() == eng2.InstanceID() && rb.InstanceID() != firstInstance
	})

	// Explicit Snapshot() call after restart must reset cursor downwards AND clear stale core_offline banner (Gemini #5).
	snap2 := rb.Snapshot()
	st.Hydrate(snap2)
	if rb.LastEventSeq() >= 15 || st.LastEventSeq() >= 15 {
		t.Fatalf("expected cursor reset downwards after restart, got bridge=%d state=%d", rb.LastEventSeq(), st.LastEventSeq())
	}
	if st.ErrorBanner() != "" {
		t.Fatalf("expected stale core_offline error banner cleared after reconnect, got %q", st.ErrorBanner())
	}

	if err := rb.Send(model.Command{
		ClientID:  "desktop-reconnect",
		RequestID: "after-restart-1",
		Kind:      model.CmdSendMessage,
		Text:      "Message after Core restart",
	}); err != nil {
		t.Fatalf("Send after Core restart: %v", err)
	}
	waitCond(t, 3*time.Second, "client receives low-seq message after reconnect", func() bool {
		for _, m := range st.Messages() {
			if m.Text == "Message after Core restart" {
				return true
			}
		}
		return false
	})
	if st.ChatDraft() != "preserve me across core restart" {
		t.Fatalf("draft lost after Core reconnect: %q", st.ChatDraft())
	}
}
