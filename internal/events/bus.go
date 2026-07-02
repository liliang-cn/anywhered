// Package events provides an in-memory pub/sub for per-run event fan-out to
// WebSocket subscribers, plus the canonical event type names (types.go).
//
// Copied from agent-as-a-service and decoupled from its `store` package: the
// event payload type `Event` is defined here instead of store.RunEvent, so the
// bus has no database dependency. The orchestrator persists events separately
// if needed; the bus exists purely for low-latency live streaming.
package events

import (
	"sync"
	"time"
)

// Event is the unit fanned out to live subscribers. It is self-contained
// (no store dependency). Seq is a per-run monotonic sequence the orchestrator
// stamps so clients can replay/resume by sequence.
type Event struct {
	RunID      string         `json:"run_id"`
	Seq        int64          `json:"seq"`
	Type       string         `json:"type"` // one of the Type* constants in types.go
	Payload    map[string]any `json:"payload,omitempty"`
	OccurredAt time.Time      `json:"occurred_at"`
}

type Bus struct {
	mu   sync.RWMutex
	subs map[string]map[chan Event]struct{} // runID -> subscribers
}

func NewBus() *Bus {
	return &Bus{subs: make(map[string]map[chan Event]struct{})}
}

// Publish delivers an event to all current subscribers of the run. Sends are
// non-blocking: slow consumers drop events and must replay from the store.
func (b *Bus) Publish(e Event) {
	b.mu.RLock()
	subs := b.subs[e.RunID]
	chans := make([]chan Event, 0, len(subs))
	for ch := range subs {
		chans = append(chans, ch)
	}
	b.mu.RUnlock()
	for _, ch := range chans {
		select {
		case ch <- e:
		default:
			// Drop on backpressure; the subscriber falls back to replay.
		}
	}
}

// Subscribe returns a buffered channel of live events for a run. The caller
// must invoke the returned cancel func when finished.
func (b *Bus) Subscribe(runID string, buf int) (<-chan Event, func()) {
	if buf <= 0 {
		buf = 64
	}
	ch := make(chan Event, buf)
	b.mu.Lock()
	if b.subs[runID] == nil {
		b.subs[runID] = make(map[chan Event]struct{})
	}
	b.subs[runID][ch] = struct{}{}
	b.mu.Unlock()
	cancel := func() {
		b.mu.Lock()
		if set, ok := b.subs[runID]; ok {
			delete(set, ch)
			if len(set) == 0 {
				delete(b.subs, runID)
			}
		}
		b.mu.Unlock()
		close(ch)
	}
	return ch, cancel
}
