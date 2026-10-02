package openclaw

import (
	"fmt"
	"strings"
	"time"

	"github.com/liliang-cn/anywhered/internal/inbox"
	"github.com/liliang-cn/anywhered/internal/reach"
)

// A network error never reaches a hook. When Claude Code's API call fails it
// prints the error and returns to the prompt — no Stop, no Notification,
// nothing in the event feed at all. Four thousand recorded events contain not
// one of them. So the exception cannot be detected by matching text; what can be
// detected is that the agent stopped breathing.
//
// The watcher therefore starts from SILENCE: an agent that was mid-turn and has
// produced no event for a while has hit a network error, crashed, or is stuck
// behind something that never appeared in the feed. Silence alone is a weak
// signal though — a long build is silent too — so once a session has been quiet
// for a few minutes its screen is read (see screen.go), which usually says
// exactly what is wrong and costs ten minutes less to find out.
//
// It also re-raises a question left unanswered, which otherwise sounds once and
// is gone.

// watchEvery is how often silence is re-checked. A minute is fine: the
// thresholds are in the tens of minutes, so the tick only bounds how late a
// notice can be.
const watchEvery = time.Minute

// watchLimits are the silences worth speaking up about.
type watchLimits struct {
	stalled time.Duration // mid-turn silence with nothing else to go on
	probe   time.Duration // mid-turn silence worth reading the screen over
	waiting time.Duration // an unanswered question: nudge once more
	maxAge  time.Duration // ignore sessions older than this
	perTick int           // most notices to raise at once
}

var defaultLimits = watchLimits{
	stalled: 12 * time.Minute,
	// Reading the screen settles in seconds what silence needs twelve minutes to
	// suggest, so look much sooner — and only at agents that have gone quiet.
	// Ninety seconds rather than three minutes because the thing being looked for
	// is transient: "will retry in 2m 35s" is gone once the retry succeeds, so a
	// network wobble that resolves inside the probe delay is never seen at all.
	probe:   90 * time.Second,
	waiting: 10 * time.Minute,
	// The inbox is persisted, so a restart sees days of finished sessions. Without
	// a cutoff every one of them would look "silent for three days" and the first
	// tick would be a flood.
	maxAge:  90 * time.Minute,
	perTick: 3,
}

// watcher remembers what it has already said, so a silence is reported once
// rather than every minute. A new event from a session re-arms it.
type watcher struct {
	limits watchLimits
	seen   map[string]watchState
	// since is when this watcher began looking. A silence that started before it
	// did is not news it can honestly report — see check.
	since time.Time
}

type watchState struct {
	last  time.Time       // the session's last event when we last looked
	fired map[string]bool // kinds already reported for that stretch of silence
}

func newWatcher() *watcher {
	return &watcher{limits: defaultLimits, seen: map[string]watchState{}}
}

// since marks when this watcher started, so it can tell a silence it has been
// watching from one that was already there.
func (w *watcher) start(now time.Time) {
	if w.since.IsZero() {
		w.since = now
	}
}

// pause records that the watcher was not looking just now.
//
// Called on every tick while notifications are muted. Without it, "别吵我" for an
// hour and then turning notifications back on replays the whole hour: every
// agent that went quiet meanwhile is still quiet, so all of them look like fresh
// news. Moving the horizon forward means resuming starts a new watch rather than
// reopening the old one — which is what muting meant in the first place, since
// notices raised during a mute are dropped rather than saved up.
func (w *watcher) pause(now time.Time) { w.since = now }

// snapshot is one session collapsed to what the watcher needs.
type snapshot struct {
	id, project, agent, state, summary, tty string
	last                                    time.Time
	gone                                    bool
}

// label names the session the way the relay does: project and agent.
func (s snapshot) label() string { return label(s.agent, "/"+s.project) }

// snapshots collapses the feed into one entry per session.
func snapshots(events []inbox.Event, live map[string]bool) []snapshot {
	byID := map[string]*snapshot{}
	order := []string{}
	for _, ev := range events {
		if ev.SessionID == "" {
			continue
		}
		cur, ok := byID[ev.SessionID]
		if !ok {
			cur = &snapshot{id: ev.SessionID}
			byID[ev.SessionID] = cur
			order = append(order, ev.SessionID)
		}
		if !ev.OccurredAt.Before(cur.last) {
			cur.last = ev.OccurredAt
			cur.state = activity(ev.Type)
			cur.summary = ev.Summary
			if p := projectName(ev.Cwd); p != "?" {
				cur.project = p
			}
			if ev.Agent != "" {
				cur.agent = ev.Agent
			}
			if ev.Tty != "" {
				cur.tty = ev.Tty
			}
		}
	}
	out := make([]snapshot, 0, len(byID))
	for _, id := range order {
		s := byID[id]
		s.gone = reach.For(events, live, id).Gone
		out = append(out, *s)
	}
	return out
}

// activity classifies a session by its most recent event.
//
// Only "working" is alarmed on. A slash command or a finished turn is a resting
// point — the agent is not expected to produce anything until someone types.
func activity(eventType string) string {
	switch eventType {
	case "PreToolUse", "PostToolUse", "UserPromptSubmit", "SessionStart":
		return "working"
	case "Notification", "human_input_required":
		return "waiting"
	default: // Stop, SubagentStop, SlashCommand
		return "resting"
	}
}

// check returns the notices to send now, and records them so they are not
// repeated until the session moves again.
func (w *watcher) check(sessions []snapshot, now time.Time, peek peekFunc) []string {
	w.start(now)
	var out []string
	// Mark every session present BEFORE deciding anything. Doing it inside the
	// alarm loop meant that stopping early at perTick left the remaining sessions
	// unmarked, so the cleanup below deleted their "already said this" state and
	// they alarmed again on the next tick.
	live := map[string]bool{}
	for _, s := range sessions {
		live[s.id] = true
	}
	for _, s := range sessions {
		silence := now.Sub(s.last)
		if silence > w.limits.maxAge {
			continue
		}
		// A closed tab is something the person did on purpose, not an incident.
		if s.gone {
			continue
		}
		// Whether this watcher saw the silence begin. A silence already underway
		// when it started is not something it witnessed, and it cannot know whether
		// the previous process reported it — restarting the daemon otherwise
		// re-fires "还在等你" for a question asked ninety minutes earlier.
		//
		// That reasoning covers what is INFERRED from silence. It does not cover
		// what is READ OFF THE SCREEN: "will retry in 2m 35s · check your network"
		// is evidence the trouble is happening now, and suppressing it because the
		// daemon restarted mid-retry is how a network error goes unreported.
		witnessed := !s.last.Before(w.since)
		st, ok := w.seen[s.id]
		if !ok || !st.last.Equal(s.last) {
			st = watchState{last: s.last, fired: map[string]bool{}}
		}
		kind, msg := "", ""
		switch {
		case s.state == "working" && silence >= w.limits.probe:
			kind, msg = w.diagnose(s, silence, peek, witnessed)
		case witnessed && s.state == "waiting" && silence >= w.limits.waiting:
			kind = "waiting"
			msg = fmt.Sprintf("🔔 还在等你 [%s]\n\n%s前问了你,还没有回答。", s.label(), roundMinutes(silence))
			if s.summary != "" {
				msg += "\n" + truncate(s.summary, 200)
			}
		}
		if kind != "" && !st.fired[kind] {
			st.fired[kind] = true
			out = append(out, msg)
		}
		w.seen[s.id] = st
		if len(out) >= w.limits.perTick {
			break
		}
	}
	// Forget sessions that have aged out of the feed entirely.
	for id := range w.seen {
		if !live[id] {
			delete(w.seen, id)
		}
	}
	return out
}

// peekFunc reads what is on a session's screen. It may be nil, and may return
// "" — reading is best-effort, and its absence only costs precision.
type peekFunc func(tty string) string

// diagnose decides what, if anything, to say about an agent that has gone quiet
// mid-turn. It returns an empty kind to stay silent.
//
// The screen is consulted first because it is the only place that distinguishes
// a broken agent from a busy one, and because it can say so in seconds where
// silence alone takes twelve minutes to become suspicious. Only when the screen
// says nothing recognisable does the long silence itself become the evidence.
func (w *watcher) diagnose(s snapshot, silence time.Duration, peek peekFunc, witnessed bool) (kind, msg string) {
	var seen screenKind
	var line string
	if peek != nil && s.tty != "" {
		seen, line = readScreen(peek(s.tty))
	}
	switch seen {
	case screenBusy:
		// A long build produces no events either. Nothing is wrong.
		return "", ""
	case screenTrouble:
		return "trouble", fmt.Sprintf("⚠️ 卡在网络/接口上了 [%s]\n\n已经 %s 没动静,屏幕上是:\n%s",
			s.label(), roundMinutes(silence), truncate(line, 200))
	case screenAsking:
		return "asking", fmt.Sprintf("🔔 它在等你回答 [%s]\n\n%s前停在这里,没有弹通知:\n%s",
			s.label(), roundMinutes(silence), truncate(line, 200))
	}
	// Nothing legible on screen, so all that is left is the silence itself —
	// which only means something if this watcher saw it start.
	if !witnessed || silence < w.limits.stalled {
		return "", ""
	}
	msg = fmt.Sprintf("⚠️ 没动静了 [%s]\n\n%s 没有新动作,屏幕上也看不出在忙什么 —— 可能是崩了或者卡住了。",
		s.label(), roundMinutes(silence))
	if s.summary != "" {
		msg += "\n最后一步: " + truncate(s.summary, 120)
	}
	return "stalled", msg
}

// roundMinutes renders a silence the way a person would say it.
func roundMinutes(d time.Duration) string {
	m := int(d.Minutes())
	if m < 60 {
		return fmt.Sprintf("%d 分钟", m)
	}
	h, rem := m/60, m%60
	if rem == 0 {
		return fmt.Sprintf("%d 小时", h)
	}
	return fmt.Sprintf("%d 小时 %d 分钟", h, rem)
}

// failure signatures are matched at the START of a line. Prose about errors is
// constant in an agent's replies ("修好了这个 error", "加了限速返回 429"), so a
// substring match anywhere would cry wolf on nearly every turn; the one lexical
// hit in 4000 recorded events was exactly such a false positive.
var failureMarks = []string{
	"api error",
	"error: ",
	"fatal:",
	"panic:",
	"traceback (most recent call last)",
	"connection error",
	"request timed out",
	"fetch failed",
	"econnreset",
	"etimedout",
	"socket hang up",
	"overloaded_error",
}

// failed reports whether an agent's own words say the turn ended badly.
func failed(text string) bool {
	for _, line := range strings.Split(text, "\n") {
		line = strings.ToLower(strings.TrimSpace(line))
		line = strings.TrimLeft(line, "*_#>-• ")
		for _, mark := range failureMarks {
			if strings.HasPrefix(line, mark) {
				return true
			}
		}
	}
	return false
}
