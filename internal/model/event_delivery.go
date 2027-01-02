package model

// QueueLocalEvent is for bounded desktop subscriptions with one serialized
// producer. Reserve the final slot for a refresh request so an overrun never
// leaves the UI permanently behind, even if the dropped event was the last
// event in a turn. The consumer reads a fresh snapshot on a nil snapshot event.
// Return true only for actual delivery (notably for reminder reachability).
func QueueLocalEvent(ch chan Event, ev Event) bool {
	if len(ch) >= cap(ch)-1 {
		select {
		case ch <- Event{Kind: EventSnapshot, Timestamp: ev.Timestamp, InstanceID: ev.InstanceID}:
		default:
		}
		return false
	}
	ch <- ev
	return true
}
