package orchestrator

import (
	"context"
	"sync"
	"time"

	"github.com/liliang-cn/anywhered/internal/events"
	"github.com/liliang-cn/anywhered/internal/ringbuf"
)

// Run states.
const (
	StateRunning     = "running"
	StateCompleted   = "completed"
	StateFailed      = "failed"
	StateCancelled   = "cancelled"
	StateInterrupted = "interrupted" // was running when the daemon stopped
)

const scrollbackBytes = 256 * 1024

// Run is the in-memory model of one agent invocation. It owns the structured
// event log (replayable by seq), the raw terminal scrollback, and the live
// terminal byte fan-out.
type Run struct {
	ID       string
	Provider string
	Prompt   string
	Cwd      string

	mu        sync.Mutex
	state     string
	seq       int64
	evlog     []events.Event
	cancel    context.CancelFunc
	sessionID string // provider session/thread id, captured for --resume

	// resumeSessionID, when set, tells the provider to continue a prior
	// session instead of starting fresh.
	resumeSessionID string
	// continueLast continues the most recent conversation in Cwd (claude -c).
	continueLast bool

	// Session stats captured from the provider's stream (init + usage events).
	infoModel  string
	infoMCPs   int // # MCP servers
	infoMemory int // # CLAUDE.md / memory files loaded
	ctxTokens  int // latest context size (input + cache tokens) for Context %

	ring     *ringbuf.Ring
	termMu   sync.Mutex
	termSubs map[chan []byte]struct{}
	termDone bool
}

// SessionStat is a compact snapshot of a run's live stats.
type SessionStat struct {
	Model      string `json:"model,omitempty"`
	MCPs       int    `json:"mcps"`
	Memory     int    `json:"memory"`      // CLAUDE.md files
	CtxTokens  int    `json:"ctx_tokens"`  // current context window usage
	CtxPercent int    `json:"ctx_percent"` // of a 200k window, 0–100
}

// setInitInfo records model / MCP / memory counts from the init event.
func (r *Run) setInitInfo(model string, mcps, memory int) {
	r.mu.Lock()
	if model != "" {
		r.infoModel = model
	}
	r.infoMCPs = mcps
	r.infoMemory = memory
	r.mu.Unlock()
}

// setContextTokens records the latest context window usage (input + cache).
func (r *Run) setContextTokens(n int) {
	if n <= 0 {
		return
	}
	r.mu.Lock()
	r.ctxTokens = n
	r.mu.Unlock()
}

func (r *Run) Stat() SessionStat {
	r.mu.Lock()
	defer r.mu.Unlock()
	pct := r.ctxTokens * 100 / 200_000
	if pct > 100 {
		pct = 100
	}
	return SessionStat{Model: r.infoModel, MCPs: r.infoMCPs, Memory: r.infoMemory,
		CtxTokens: r.ctxTokens, CtxPercent: pct}
}

func newRun(id, prov, prompt, cwd, resumeSessionID string, continueLast bool, cancel context.CancelFunc) *Run {
	return &Run{
		ID:              id,
		Provider:        prov,
		Prompt:          prompt,
		Cwd:             cwd,
		resumeSessionID: resumeSessionID,
		continueLast:    continueLast,
		state:           StateRunning,
		ring:            ringbuf.New(scrollbackBytes),
		termSubs:        make(map[chan []byte]struct{}),
		cancel:          cancel,
	}
}

// newHistoricalRun reconstructs a finished run loaded from disk. It has no live
// process: terminal is closed, cancel is a no-op.
func newHistoricalRun(id, prov, prompt, cwd, state, sessionID string, evs []events.Event, scrollback []byte) *Run {
	r := &Run{
		ID:        id,
		Provider:  prov,
		Prompt:    prompt,
		Cwd:       cwd,
		state:     state,
		sessionID: sessionID,
		evlog:     evs,
		ring:      ringbuf.New(scrollbackBytes),
		termSubs:  make(map[chan []byte]struct{}),
		termDone:  true,
		cancel:    func() {},
	}
	if len(evs) > 0 {
		r.seq = evs[len(evs)-1].Seq
	}
	r.ring.Write(scrollback)
	return r
}

// beginFollowUp re-arms a finished run for another turn: it resumes the prior
// provider session, installs a fresh cancel func, and flips state back to
// running. Events from the new turn keep flowing under the same run id, so the
// whole conversation stays in one run.
func (r *Run) beginFollowUp(sid string, cancel context.CancelFunc) {
	r.mu.Lock()
	r.resumeSessionID = sid
	r.continueLast = false
	r.cancel = cancel
	r.state = StateRunning
	r.mu.Unlock()
}

func (r *Run) setSessionID(id string) {
	if id == "" {
		return
	}
	r.mu.Lock()
	r.sessionID = id
	r.mu.Unlock()
}

func (r *Run) SessionID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessionID
}

func (r *Run) State() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

func (r *Run) setState(s string) {
	r.mu.Lock()
	r.state = s
	r.mu.Unlock()
}

// appendEvent stamps the provider/lifecycle event with a per-run sequence and
// timestamp, records it in the replay log, and returns the stamped event.
func (r *Run) appendEvent(typ string, payload map[string]any) events.Event {
	r.mu.Lock()
	r.seq++
	e := events.Event{
		RunID:      r.ID,
		Seq:        r.seq,
		Type:       typ,
		Payload:    payload,
		OccurredAt: time.Now(),
	}
	r.evlog = append(r.evlog, e)
	r.mu.Unlock()
	return e
}

// UpdatedAt returns when the run last produced an event (its latest activity),
// or the zero time if it has none yet.
func (r *Run) UpdatedAt() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n := len(r.evlog); n > 0 {
		return r.evlog[n-1].OccurredAt
	}
	return time.Time{}
}

// EventsSince returns recorded events with Seq > since (since=0 returns all).
func (r *Run) EventsSince(since int64) []events.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]events.Event, 0, len(r.evlog))
	for _, e := range r.evlog {
		if e.Seq > since {
			out = append(out, e)
		}
	}
	return out
}

// Scrollback returns a copy of the raw terminal buffer.
func (r *Run) Scrollback() []byte { return r.ring.Snapshot() }

// writeTerminal records raw bytes into scrollback and fans them out live.
func (r *Run) writeTerminal(chunk []byte) {
	r.ring.Write(chunk)
	cp := make([]byte, len(chunk))
	copy(cp, chunk)
	r.termMu.Lock()
	for ch := range r.termSubs {
		select {
		case ch <- cp:
		default: // slow subscriber drops; replays via scrollback
		}
	}
	r.termMu.Unlock()
}

// SubscribeTerminal returns a channel of live raw terminal bytes plus a cancel
// func. If the run already finished the channel is closed immediately.
func (r *Run) SubscribeTerminal() (<-chan []byte, func()) {
	ch := make(chan []byte, 256)
	r.termMu.Lock()
	if r.termDone {
		r.termMu.Unlock()
		close(ch)
		return ch, func() {}
	}
	r.termSubs[ch] = struct{}{}
	r.termMu.Unlock()
	return ch, func() {
		r.termMu.Lock()
		if _, ok := r.termSubs[ch]; ok {
			delete(r.termSubs, ch)
			close(ch)
		}
		r.termMu.Unlock()
	}
}

func (r *Run) closeTerminal() {
	r.termMu.Lock()
	r.termDone = true
	for ch := range r.termSubs {
		close(ch)
		delete(r.termSubs, ch)
	}
	r.termMu.Unlock()
}

// Info is the run's listing DTO.
func (r *Run) Info() RunInfo {
	st := r.Stat()
	return RunInfo{ID: r.ID, Provider: r.Provider, Prompt: r.Prompt,
		State: r.State(), Cwd: r.Cwd, UpdatedAt: r.UpdatedAt(),
		Model: st.Model, MCPs: st.MCPs, Memory: st.Memory, CtxPct: st.CtxPercent}
}
