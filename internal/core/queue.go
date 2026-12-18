package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

type masterMessagePayload struct {
	MsgID string `json:"msg_id"`
	Text  string `json:"text"`
}

type reminderFiredPayload struct {
	ReminderID string `json:"reminder_id"`
	Text       string `json:"text"`
}

type dreamTickPayload struct {
	Force bool `json:"force"`
}

type rotateSegmentPayload struct {
	Reason string `json:"reason"`
	Force  bool   `json:"force"`
}

type systemEventPayload struct {
	Action string `json:"action"`
	Reason string `json:"reason,omitempty"`
}

const systemActionSwitchHarness = "switch_harness"

func (e *Engine) signalQueue() {
	select {
	case e.wakeQueue <- struct{}{}:
	default:
	}
}

func (e *Engine) enqueueMasterMessage(msgID, text string) error {
	_, err := e.store.Enqueue(model.QueueMasterMessage, masterMessagePayload{
		MsgID: msgID,
		Text:  text,
	})
	if err != nil {
		return err
	}
	e.signalQueue()
	return nil
}

func (e *Engine) enqueueReminderFired(reminderID, text string) error {
	_, err := e.store.Enqueue(model.QueueReminderFired, reminderFiredPayload{
		ReminderID: reminderID,
		Text:       text,
	})
	if err != nil {
		return err
	}
	e.signalQueue()
	return nil
}

func (e *Engine) enqueueDreamTick(force bool) error {
	_, err := e.store.Enqueue(model.QueueDreamTick, dreamTickPayload{
		Force: force,
	})
	if err != nil {
		return err
	}
	e.signalQueue()
	return nil
}

func (e *Engine) enqueueRotateSegment(reason string, force bool) error {
	_, err := e.store.Enqueue(model.QueueRotateSegment, rotateSegmentPayload{
		Reason: reason,
		Force:  force,
	})
	if err != nil {
		return err
	}
	e.signalQueue()
	return nil
}

func (e *Engine) enqueueSwitchHarness(reason string) error {
	_, err := e.store.Enqueue(model.QueueSystemEvent, systemEventPayload{
		Action: systemActionSwitchHarness,
		Reason: reason,
	})
	if err != nil {
		return err
	}
	e.signalQueue()
	return nil
}

// queueLoop is the single serial consumer goroutine for the persistent main queue (D20).
func (e *Engine) queueLoop(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}

		for {
			if ctx.Err() != nil {
				return
			}
			// A standalone Core can retain accepted messages without an
			// available ACP executable. Do not claim and fail the pending work.
			if e.standalone && !e.localModelAvailable() {
				break
			}
			item, ok, err := e.store.ClaimNext()
			if err != nil {
				e.emitError(fmt.Sprintf("claim queue item: %v", err))
				break
			}
			if !ok {
				break
			}

			seq, seqErr := storage.ParseQueueSeq(item.ID)
			procErr := e.processQueueItem(ctx, item)

			if seqErr == nil {
				if procErr != nil {
					_ = e.store.MarkQueueFailed(seq, procErr.Error())
				} else {
					_ = e.store.MarkQueueDone(seq)
				}
			}
			e.emitStatusChanged()
		}

		select {
		case <-ctx.Done():
			return
		case <-e.wakeQueue:
		}
	}
}

func (e *Engine) processQueueItem(ctx context.Context, item model.QueueItem) error {
	switch item.Kind {
	case model.QueueMasterMessage:
		var p masterMessagePayload
		if err := json.Unmarshal([]byte(item.Payload), &p); err != nil {
			// Fallback to raw text if payload was not JSON.
			p.Text = item.Payload
			p.MsgID = item.RefID
		}
		return e.deliverTurn(ctx, "master", p.MsgID, p.Text)

	case model.QueueReminderFired:
		var p reminderFiredPayload
		if err := json.Unmarshal([]byte(item.Payload), &p); err != nil {
			p.Text = item.Payload
			p.ReminderID = item.RefID
		}
		return e.deliverTurn(ctx, "reminder", "", p.Text)

	case model.QueueDreamTick:
		defer e.dreamQueued.Store(false)
		var p dreamTickPayload
		_ = json.Unmarshal([]byte(item.Payload), &p)
		_, err := e.TriggerDream(ctx, p.Force)
		if err != nil {
			e.emitError(fmt.Sprintf("dream pass failed: %v", err))
		}
		return err

	case model.QueueRotateSegment:
		var p rotateSegmentPayload
		if err := json.Unmarshal([]byte(item.Payload), &p); err != nil {
			p.Reason = strings.TrimSpace(item.Payload)
			p.Force = true
		}
		if p.Reason == "" {
			p.Reason = "manual_rotate"
		}
		_, err := e.RotateNow(ctx, p.Reason, p.Force)
		if err != nil {
			e.emitError(fmt.Sprintf("segment rotate failed: %v", err))
		}
		return err

	case model.QueueSystemEvent:
		var p systemEventPayload
		if err := json.Unmarshal([]byte(item.Payload), &p); err != nil {
			return fmt.Errorf("core: decode system queue payload: %w", err)
		}
		switch p.Action {
		case systemActionSwitchHarness:
			return e.handleSwitchHarness(p.Reason)
		default:
			return nil
		}

	default:
		return fmt.Errorf("core: unknown queue item kind %q", item.Kind)
	}
}
