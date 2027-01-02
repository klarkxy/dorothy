package ui_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/core"
	"dorothy/internal/model"
	desktop "dorothy/internal/ui"
)

// Simulate a missing acknowledgement after a real local Core accepted the
// command. This exercises explicit user retry beyond the transport retry.
type lostReceipt struct {
	*desktop.RemoteBridge
	lost bool
}

func (b *lostReceipt) Send(cmd model.Command) error {
	if err := b.RemoteBridge.Send(cmd); err != nil {
		return err
	}
	if !b.lost {
		b.lost = true
		return errors.New("reply lost")
	}
	return nil
}

func TestComposerLocalCoreReceipt(t *testing.T) {
	dir := t.TempDir()
	token := strings.Repeat("c", 64)
	eng, _, err := core.StartLocal(t.Context(), core.LocalOptions{DataDir: dir, Standalone: true, OwnerToken: token})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()
	address := eng.IPCInfo()
	bridge := func(t *testing.T, credential string) *desktop.RemoteBridge {
		t.Helper()
		rb, err := desktop.NewRemoteBridge(t.Context(), desktop.RemoteBridgeOptions{Addr: address.Addr, Token: credential})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rb.Close() })
		return rb
	}
	t.Run("read only connection", func(t *testing.T) {
		st := desktop.NewState(bridge(t, address.Token))
		defer st.Shutdown()
		st.SetChatDraft("请保留这条尚未获准的消息")
		_, sent, err := st.SubmitComposerDraft(st.ChatDraft())
		if err == nil || sent || !strings.Contains(st.ErrorBanner(), "DOROTHY_OWNER_TOKEN") || st.ChatDraft() == "" || len(eng.Snapshot().Messages) != 0 {
			t.Fatalf("unexpected rejection state: sent=%t err=%v banner=%q", sent, err, st.ErrorBanner())
		}
	})
	t.Run("lost receipt", func(t *testing.T) {
		st := desktop.NewState(&lostReceipt{RemoteBridge: bridge(t, token)})
		defer st.Shutdown()
		st.SetChatDraft("重试一次，只能入队一次")
		_, sent, err := st.SubmitComposerDraft(st.ChatDraft())
		if err == nil || sent || st.ChatDraft() == "" {
			t.Fatal("failed submission must keep the draft")
		}
		_, sent, err = st.SubmitComposerDraft(st.ChatDraft())
		if err != nil || !sent || st.ChatDraft() != "" {
			t.Fatal("retry failed", err)
		}
		if snap := eng.Snapshot(); len(snap.Messages) != 1 || snap.Status.PendingQueue != 1 {
			t.Fatalf("unexpected counts: messages=%d pending=%d", len(snap.Messages), snap.Status.PendingQueue)
		}
	})
	t.Run("pending Enter and button", func(t *testing.T) {
		st := desktop.NewState(bridge(t, token))
		defer st.Shutdown()
		updates := make(chan func(), 2)
		st.SetWindowControls(&desktop.WindowControls{Update: func(fn func()) { updates <- fn }})
		tt := ui.NewTester(st.Render, 460, 780)
		tt.Type("消息在确认前可见")
		tt.Key(0, ui.KeyEnter)
		tt.Frame()
		if st.ChatDraft() == "" {
			t.Fatal("draft cleared before receipt")
		}
		tt.Key(0, ui.KeyEnter)
		tt.Frame()
		select {
		case apply := <-updates:
			apply()
		case <-time.After(4 * time.Second):
			t.Fatal("missing UI update")
		}
		tt.Frame()
		if st.ChatDraft() != "" || st.ErrorBanner() != "" {
			t.Fatalf("draft=%q error=%q", st.ChatDraft(), st.ErrorBanner())
		}
		tt.Type("另一条消息")
		if err := tt.Click("发送"); err != nil {
			t.Fatal(err)
		}
		if err := tt.Click("给 Dorothy 的消息"); err != nil {
			t.Fatal(err)
		}
		tt.Type("，继续修改")
		if !strings.Contains(st.ChatDraft(), "继续修改") {
			t.Fatalf("failed to edit pending message: %q", st.ChatDraft())
		}
		select {
		case apply := <-updates:
			apply()
		case <-time.After(4 * time.Second):
			t.Fatal("missing button receipt")
		}
		tt.Frame()
		if !strings.Contains(st.ChatDraft(), "继续修改") {
			t.Fatalf("late receipt erased edits: %q", st.ChatDraft())
		}
		if snap := eng.Snapshot(); len(snap.Messages) != 3 || snap.Status.PendingQueue != 3 || snap.Messages[2].Text != "另一条消息" {
			t.Fatalf("unexpected messages after Enter and button: %+v", snap.Messages)
		}
	})
}
