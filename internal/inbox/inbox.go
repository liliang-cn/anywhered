// Package inbox is a global, cross-agent event feed. Agents running anywhere
// (terminal sessions, or claude/codex the user launches directly) report
// events through Claude Code-style hooks; the daemon collects them here so the
// app shows one unified stream of approvals, tool runs, and completions.
package inbox

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Event is one item in the unified feed.
type Event struct {
	ID          string    `json:"id"`
	Seq         int64     `json:"seq"`
	Agent       string    `json:"agent"` // claude-code, codex, ...
	Type        string    `json:"type"`  // PreToolUse | PostToolUse | Notification | Stop | ...
	SessionID   string    `json:"session_id,omitempty"`
	Cwd         string    `json:"cwd,omitempty"`
	Tool        string    `json:"tool,omitempty"`
	Summary     string    `json:"summary,omitempty"`
	Text        string    `json:"text,omitempty"`         // full assistant reply (Stop, from transcript)
	TmuxPane    string    `json:"tmux_pane,omitempty"`    // set when the agent runs inside tmux
	TmuxSession string    `json:"tmux_session,omitempty"` // session name owning TmuxPane (resolved on ingest)
	Tty         string    `json:"tty,omitempty"`          // controlling terminal (e.g. /dev/ttys003); lets a terminal tab be typed into
	Transcript  string    `json:"-"`                      // Claude Code transcript path (server-side only)
	Options     []string  `json:"options,omitempty"`      // choices, when Type == "human_input_required"
	OccurredAt  time.Time `json:"occurred_at"`
}

// PaneForSession returns the most recent tmux pane reported for a session id
// (empty if the session isn't running in tmux / unknown).
func (b *Inbox) PaneForSession(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := len(b.events) - 1; i >= 0; i-- {
		if b.events[i].SessionID == sessionID && b.events[i].TmuxPane != "" {
			return b.events[i].TmuxPane
		}
	}
	return ""
}

const (
	capacity   = 4000 // global safety cap
	perSession = 250  // per-session cap so one busy session can't evict others' history
)

// trim enforces the per-session cap first (so a chatty session can't push another
// session's history out of the buffer), then the global cap. Assumes b.mu held.
func (b *Inbox) trim() {
	counts := map[string]int{}
	for _, e := range b.events {
		if e.SessionID != "" {
			counts[e.SessionID]++
		}
	}
	drop := map[string]int{} // how many oldest of each over-cap session to skip
	for sid, n := range counts {
		if n > perSession {
			drop[sid] = n - perSession
		}
	}
	if len(drop) > 0 {
		kept := make([]Event, 0, len(b.events))
		for _, e := range b.events {
			if e.SessionID != "" && drop[e.SessionID] > 0 {
				drop[e.SessionID]--
				continue
			}
			kept = append(kept, e)
		}
		b.events = kept
	}
	if len(b.events) > capacity {
		b.events = b.events[len(b.events)-capacity:]
	}
}

// TranscriptForSession returns the Claude Code transcript path for a session.
// Fast path: the exact path a hook reported this run. Robust fallback: the
// transcript is always <session-id>.jsonl somewhere under ~/.claude/projects/,
// so glob by the (unique) session id — the cwd→dir encoding isn't 1:1, so
// deriving the dir from cwd is unreliable.
func (b *Inbox) TranscriptForSession(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	b.mu.Lock()
	var hooked string
	for i := len(b.events) - 1; i >= 0; i-- {
		if b.events[i].SessionID == sessionID && b.events[i].Transcript != "" {
			hooked = b.events[i].Transcript
			break
		}
	}
	b.mu.Unlock()
	if hooked != "" {
		if _, err := os.Stat(hooked); err == nil {
			return hooked
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	if m, _ := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", sessionID+".jsonl")); len(m) > 0 {
		return m[0]
	}
	return ""
}

// EventsForSession returns every buffered event for one session (oldest→newest).
func (b *Inbox) EventsForSession(sessionID string) []Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []Event
	for _, e := range b.events {
		if e.SessionID == sessionID {
			out = append(out, e)
		}
	}
	return out
}

// Inbox keeps a bounded history and fans new events out to subscribers.
// When path is set the feed is persisted to disk so Local sessions survive a
// daemon restart.
type Inbox struct {
	mu     sync.Mutex
	seq    int64
	events []Event
	subs   map[chan Event]struct{}
	path   string
	saveCh chan struct{}
}

// New creates an inbox. If path is non-empty, prior events are loaded from it
// and new ones are persisted (debounced).
func New(path string) *Inbox {
	b := &Inbox{subs: make(map[chan Event]struct{}), path: path}
	if path != "" {
		b.load()
		b.saveCh = make(chan struct{}, 1)
		go b.saveLoop()
	}
	return b
}

func (b *Inbox) load() {
	data, err := os.ReadFile(b.path)
	if err != nil {
		return
	}
	var evs []Event
	if json.Unmarshal(data, &evs) != nil {
		return
	}
	if len(evs) > capacity {
		evs = evs[len(evs)-capacity:]
	}
	b.events = evs
	for _, e := range evs {
		if e.Seq > b.seq {
			b.seq = e.Seq
		}
	}
}

// saveLoop debounces persistence so a burst of events is one disk write.
func (b *Inbox) saveLoop() {
	for range b.saveCh {
		time.Sleep(400 * time.Millisecond)
		b.mu.Lock()
		snap := make([]Event, len(b.events))
		copy(snap, b.events)
		b.mu.Unlock()
		data, err := json.Marshal(snap)
		if err != nil {
			continue
		}
		tmp := b.path + ".tmp"
		if os.WriteFile(tmp, data, 0o644) == nil {
			_ = os.Rename(tmp, b.path)
		}
	}
}

func (b *Inbox) markDirty() {
	if b.saveCh == nil {
		return
	}
	select {
	case b.saveCh <- struct{}{}:
	default: // a save is already pending; it'll pick up the latest snapshot
	}
}

// ensureDir makes the parent dir for the inbox file (called once from main).
func EnsureDir(path string) { _ = os.MkdirAll(filepath.Dir(path), 0o755) }

// Add stamps the event with id/seq/time, stores it, and broadcasts it.
func (b *Inbox) Add(e Event) Event {
	b.mu.Lock()
	b.seq++
	e.Seq = b.seq
	if e.ID == "" {
		e.ID = newID()
	}
	if e.OccurredAt.IsZero() {
		e.OccurredAt = time.Now()
	}
	b.events = append(b.events, e)
	b.trim()
	subs := make([]chan Event, 0, len(b.subs))
	for ch := range b.subs {
		subs = append(subs, ch)
	}
	b.mu.Unlock()

	for _, ch := range subs {
		select {
		case ch <- e:
		default: // slow subscriber drops; it can re-list
		}
	}
	b.markDirty() // persist (debounced)
	return e
}

// Recent returns up to limit most-recent events (oldest -> newest).
func (b *Inbox) Recent(limit int) []Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	if limit <= 0 || limit > len(b.events) {
		limit = len(b.events)
	}
	out := make([]Event, limit)
	copy(out, b.events[len(b.events)-limit:])
	return out
}

// Subscribe returns a channel of live events plus a cancel func.
func (b *Inbox) Subscribe(buf int) (<-chan Event, func()) {
	if buf <= 0 {
		buf = 64
	}
	ch := make(chan Event, buf)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		if _, ok := b.subs[ch]; ok {
			delete(b.subs, ch)
			close(ch)
		}
		b.mu.Unlock()
	}
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
