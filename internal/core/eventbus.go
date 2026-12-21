package core

import (
	"fmt"
	"strings"

	"dorothy/internal/model"
)

const defaultEventBufferSize = 512

// EventFilter scopes an event replay or live subscription to a specific branch or
// read-only background segment (D163, D164). Empty fields match all events.
type EventFilter struct {
	BranchRef string
	SegmentID string
}

func (f EventFilter) matches(ev model.Event) bool {
	// Always deliver snapshots, status, errors, and notification events unless
	// explicitly pinned to a specific read-only segment.
	segFilter := strings.TrimSpace(f.SegmentID)
	if segFilter != "" {
		if ev.Kind == model.EventSnapshot || ev.Kind == model.EventError {
			return true
		}
		if ev.SegmentID != "" {
			return ev.SegmentID == segFilter
		}
		if ev.Message != nil && ev.Message.SegmentID != "" {
			return ev.Message.SegmentID == segFilter
		}
		if ev.BranchChange != nil {
			return ev.BranchChange.NewSegmentID == segFilter ||
				ev.BranchChange.OldSegmentID == segFilter ||
				ev.BranchChange.BackgroundSegmentID == segFilter
		}
		return false
	}

	branchFilter := strings.TrimSpace(f.BranchRef)
	if branchFilter != "" && ev.BranchRef != "" && ev.BranchRef != branchFilter {
		return false
	}
	return true
}

type eventSubscriber struct {
	id         uint64
	ch         chan model.Event
	filter     EventFilter
	replayable bool
	clientID   string
	notifiable bool
}

// InstanceID returns the unique runtime identifier of this Core process startup.
// Clients compare InstanceID across reconnects to detect a Core restart (V2-47, V2-49).
func (e *Engine) InstanceID() string {
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	return e.instanceID
}

// LastEventSeq returns the highest monotonic event cursor assigned by this Core instance.
func (e *Engine) LastEventSeq() uint64 {
	e.subMu.RLock()
	defer e.subMu.RUnlock()
	return e.eventSeq
}

// ReplayEvents returns missed events strictly after afterSeq from Core's bounded
// replay buffer, or sets SnapshotRequired=true when the cursor gap exceeds the buffer
// window or the client's instanceID no longer matches this Core (V2-47).
func (e *Engine) ReplayEvents(afterSeq uint64, limit int, expectedInstanceID string, filter EventFilter) model.EventReplayResponse {
	instanceID := e.InstanceID()

	e.subMu.RLock()
	defer e.subMu.RUnlock()

	return e.replayEventsLocked(instanceID, afterSeq, limit, expectedInstanceID, filter)
}

// Both replay and stream attachment must see the same bounded window. Sequence
// numbers are contiguous and start at one, even when a reader filters events.
func (e *Engine) replayEventsLocked(instanceID string, afterSeq uint64, limit int, expectedInstanceID string, filter EventFilter) model.EventReplayResponse {
	resp := model.EventReplayResponse{
		InstanceID:   instanceID,
		LastEventSeq: e.eventSeq,
		Events:       []model.Event{},
	}
	if len(e.eventLog) > 0 {
		resp.OldestSeq = e.eventSeq - uint64(len(e.eventLog)) + 1
	}

	if exp := strings.TrimSpace(expectedInstanceID); exp != "" && exp != instanceID {
		resp.SnapshotRequired = true
		resp.Reason = "core_instance_changed"
		return resp
	}
	if afterSeq > e.eventSeq {
		resp.SnapshotRequired = true
		resp.Reason = "cursor_ahead_of_core"
		return resp
	}
	if afterSeq == e.eventSeq {
		return resp
	}
	if len(e.eventLog) == 0 {
		if e.eventSeq > afterSeq {
			resp.SnapshotRequired = true
			resp.Reason = "event_buffer_empty"
		}
		return resp
	}
	oldest := resp.OldestSeq
	if afterSeq+1 < oldest {
		resp.SnapshotRequired = true
		resp.Reason = fmt.Sprintf("cursor_gap_exceeded_buffer (after_seq=%d, oldest=%d)", afterSeq, oldest)
		return resp
	}

	for offset := afterSeq; offset < e.eventSeq; offset++ {
		ev := e.eventLog[offset%uint64(len(e.eventLog))]
		if !filter.matches(ev) {
			continue
		}
		resp.Events = append(resp.Events, ev)
		if limit > 0 && len(resp.Events) >= limit {
			break
		}
	}
	return resp
}

// SubscribeFrom atomically captures missed events after afterSeq and registers a
// live subscriber under the same lock so no event can be lost or duplicated across
// the replay-to-live handoff (V2-47).
func (e *Engine) SubscribeFrom(afterSeq uint64, expectedInstanceID, clientID string, notifiable bool, filter EventFilter) (replay []model.Event, snapshotRequired bool, ch <-chan model.Event, unsub func()) {
	instanceID := e.InstanceID()
	outCh := make(chan model.Event, defaultSubscriberBuffer)

	e.subMu.Lock()
	if e.subsClosed {
		e.subMu.Unlock()
		close(outCh)
		return nil, false, outCh, func() {}
	}

	window := e.replayEventsLocked(instanceID, afterSeq, 0, expectedInstanceID, filter)
	replay, snapshotRequired = window.Events, window.SnapshotRequired
	e.nextSubID++
	id := e.nextSubID
	e.subscribers[id] = &eventSubscriber{
		id:         id,
		ch:         outCh,
		filter:     filter,
		replayable: true,
		clientID:   strings.TrimSpace(clientID),
		notifiable: notifiable,
	}
	e.subMu.Unlock()

	var unsubFn func()
	unsubFn = e.makeUnsubFunc(id)
	return replay, snapshotRequired, outCh, unsubFn
}

func (e *Engine) makeUnsubFunc(id uint64) func() {
	var done bool
	return func() {
		e.subMu.Lock()
		if !done {
			done = true
			if sub, ok := e.subscribers[id]; ok {
				delete(e.subscribers, id)
				close(sub.ch)
			}
		}
		e.subMu.Unlock()
	}
}

// broadcast stamps ev with a monotonic Seq and InstanceID, records it in the
// bounded replay ring, pushes it to all matching subscribers, and durably records
// pending-view notifications when no reachable client is connected (V2-46, V2-47).
func (e *Engine) broadcast(ev model.Event) {
	_ = e.broadcastWithCount(ev)
}

// broadcastWithCount emits ev and returns the number of reachable notifiable clients
// present at emission time (0 means no client could surface the notification to master).
func (e *Engine) broadcastWithCount(ev model.Event) int {
	instanceID := e.InstanceID()
	if ev.Timestamp.IsZero() {
		ev.Timestamp = e.now().UTC()
	}
	ev.InstanceID = instanceID
	if ev.SegmentID == "" && ev.Message != nil && ev.Message.SegmentID != "" {
		ev.SegmentID = ev.Message.SegmentID
	}

	e.subMu.Lock()
	if e.subsClosed {
		e.subMu.Unlock()
		return 0
	}
	e.eventSeq++
	ev.Seq = e.eventSeq
	if ev.Snapshot != nil {
		ev.Snapshot.InstanceID = instanceID
		ev.Snapshot.LastEventSeq = ev.Seq
	}
	if ev.Status != nil {
		ev.Status.InstanceID = instanceID
		ev.Status.LastEventSeq = ev.Seq
	}

	capSize := e.eventLogCap
	if capSize <= 0 {
		capSize = defaultEventBufferSize
	}
	// Grow lazily, then overwrite only the oldest slot. Never shift the
	// entire replay window under subMu for every streaming token.
	if len(e.eventLog) < capSize {
		e.eventLog = append(e.eventLog, ev)
	} else {
		e.eventLog[(ev.Seq-1)%uint64(capSize)] = ev
	}
	inProcNotifiable := 0
	deliveredStreamClients := make(map[string]struct{})
	for _, sub := range e.subscribers {
		if !sub.filter.matches(ev) {
			continue
		}
		if sub.replayable {
			select {
			case sub.ch <- ev:
			default:
				// Finish the buffered prefix and close SSE. Reconnect starts at
				// the last delivered sequence or requests a full snapshot.
				delete(e.subscribers, sub.id)
				close(sub.ch)
				continue
			}
		} else if !model.QueueLocalEvent(sub.ch, ev) {
			continue
		}
		if sub.notifiable {
			if sub.clientID == "" {
				inProcNotifiable++
			} else {
				deliveredStreamClients[sub.clientID] = struct{}{}
			}
		}
	}
	e.subMu.Unlock()

	// V2-46: judge actual notification reachability strictly by live subscribers that
	// accepted the event — passive /clients/attach sessions without an active stream
	// cannot receive push notifications and must NOT suppress PendingView persistence.
	totalNotifiable := inProcNotifiable + len(deliveredStreamClients)

	if ev.Kind == model.EventReminderNotification && ev.Reminder != nil && e.store != nil {
		notif := model.PendingNotification{
			Kind:         "reminder",
			RefID:        ev.Reminder.ID,
			EventSeq:     ev.Seq,
			Text:         ev.Reminder.Text,
			PendingView:  totalNotifiable == 0,
			Delivered:    totalNotifiable > 0,
			Acknowledged: false,
			CreatedAt:    ev.Timestamp,
		}
		if totalNotifiable == 0 {
			notif.Reason = "no_reachable_client"
		}
		if saved, err := e.store.AddPendingNotification(notif); err == nil && saved.PendingView {
			savedCopy := saved
			e.broadcast(model.Event{
				Kind:                model.EventNotificationPending,
				Timestamp:           e.now().UTC(),
				PendingNotification: &savedCopy,
			})
		}
	}

	return totalNotifiable
}
