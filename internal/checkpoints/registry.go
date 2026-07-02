// Package checkpoints coordinates "agent is waiting for a human" handoffs
// between the Tool Server (where the agent calls aas.human.await and blocks)
// and the HTTP layer (where the operator POSTs a response).
//
// The registry is process-local and not persisted: if aas restarts while a
// checkpoint is open, that goroutine is orphaned and the agent's tool call
// will time out via the context the toolserver passed in. Acceptable for
// v1 — agents can be restarted with their original prompt to recover.
package checkpoints

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// Response is what the operator sent through POST /runs/:id/respond.
// Free-form map so different stages can carry different shapes (a
// brief edit might send {"approved":true,"edits":{...}}; a yes/no
// gate might just send {"approved":true}).
type Response map[string]any

// Pending describes an open checkpoint exposed for UI listing /
// introspection. Callers must not modify the returned map.
type Pending struct {
	CheckpointID string         `json:"checkpoint_id"`
	RunID        string         `json:"run_id"`
	Stage        string         `json:"stage"`
	Summary      string         `json:"summary"`
	Options      []string       `json:"options,omitempty"`
	Extra        map[string]any `json:"extra,omitempty"`
}

// ErrUnknownCheckpoint means the caller posted a response for a
// checkpoint id that nobody is waiting on (already resolved, or made up).
var ErrUnknownCheckpoint = errors.New("unknown checkpoint")

// ErrDuplicateID guards against ID collisions if a caller fabricates ids.
var ErrDuplicateID = errors.New("checkpoint id already registered")

// Registry is the shared coordination point. Create one per process via
// New() and pass the pointer wherever toolserver / http handlers live.
type Registry struct {
	mu      sync.Mutex
	waiters map[string]*waiter
}

type waiter struct {
	pending Pending
	ch      chan Response
}

// New returns an empty Registry.
func New() *Registry {
	return &Registry{waiters: map[string]*waiter{}}
}

// Open registers a new pending checkpoint and returns a channel that will
// receive the operator's Response. Caller is responsible for closing the
// checkpoint via Resolve (success path) or Cancel (timeout / shutdown).
//
// If id is already registered, returns ErrDuplicateID.
func (r *Registry) Open(p Pending) (<-chan Response, error) {
	if p.CheckpointID == "" {
		return nil, fmt.Errorf("checkpoint requires non-empty CheckpointID")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.waiters[p.CheckpointID]; dup {
		return nil, ErrDuplicateID
	}
	w := &waiter{pending: p, ch: make(chan Response, 1)}
	r.waiters[p.CheckpointID] = w
	return w.ch, nil
}

// Await is a convenience wrapper that opens a checkpoint, blocks until a
// response arrives, and cleans up on context cancel. Returns the response
// or the context error.
func (r *Registry) Await(ctx context.Context, p Pending) (Response, error) {
	ch, err := r.Open(p)
	if err != nil {
		return nil, err
	}
	defer r.Cancel(p.CheckpointID) // no-op if Resolve already removed it

	select {
	case resp := <-ch:
		return resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Resolve delivers the operator's response to the waiting goroutine.
// Returns ErrUnknownCheckpoint if nobody is waiting. Thread-safe.
func (r *Registry) Resolve(checkpointID string, resp Response) error {
	r.mu.Lock()
	w, ok := r.waiters[checkpointID]
	if !ok {
		r.mu.Unlock()
		return ErrUnknownCheckpoint
	}
	delete(r.waiters, checkpointID)
	r.mu.Unlock()
	// Non-blocking send: the channel was created buffered=1, and we just
	// removed the waiter so nobody else can send to it.
	w.ch <- resp
	close(w.ch)
	return nil
}

// Cancel removes a pending checkpoint without delivering a response.
// Used on shutdown / timeout. Safe to call on an already-resolved id (no-op).
func (r *Registry) Cancel(checkpointID string) {
	r.mu.Lock()
	w, ok := r.waiters[checkpointID]
	if !ok {
		r.mu.Unlock()
		return
	}
	delete(r.waiters, checkpointID)
	r.mu.Unlock()
	close(w.ch)
}

// PendingForRun returns the snapshot of all open checkpoints belonging to
// the given run, for UI listings. Returned slice is a copy.
func (r *Registry) PendingForRun(runID string) []Pending {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Pending
	for _, w := range r.waiters {
		if w.pending.RunID == runID {
			out = append(out, w.pending)
		}
	}
	return out
}
