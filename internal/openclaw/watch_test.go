package openclaw

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

var noon = time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC)

// running returns a watcher that has been watching for a while, which is the
// state every alarm below assumes: a freshly started one deliberately says
// nothing about silences that began before it.
func running() *watcher {
	w := newWatcher()
	w.since = noon.Add(-24 * time.Hour)
	return w
}

func TestWatcherReportsAStalledAgent(t *testing.T) {
	// Mid-turn silence is the only trace a network error leaves: the failed API
	// call fires no hook at all.
	w := running()
	got := w.check([]snapshot{{
		id: "a", project: "edumind", state: "working", summary: "✓ Bash",
		last: noon.Add(-20 * time.Minute),
	}}, noon, nil)
	if len(got) != 1 {
		t.Fatalf("check = %v, want one notice", got)
	}
	if !strings.Contains(got[0], "没动静") || !strings.Contains(got[0], "edumind") {
		t.Fatalf("notice = %q", got[0])
	}
}

func TestWatcherSpeaksOnceUntilTheAgentMoves(t *testing.T) {
	w := running()
	stalled := snapshot{id: "a", project: "x", state: "working", last: noon.Add(-20 * time.Minute)}
	if got := w.check([]snapshot{stalled}, noon, nil); len(got) != 1 {
		t.Fatalf("first check = %v, want one notice", got)
	}
	// Same silence a minute later: saying it again every tick would be a siren.
	if got := w.check([]snapshot{stalled}, noon.Add(time.Minute), nil); len(got) != 0 {
		t.Fatalf("second check = %v, want silence", got)
	}
	// It moves, then stalls again — that is new information.
	stalled.last = noon.Add(time.Minute)
	if got := w.check([]snapshot{stalled}, noon.Add(30*time.Minute), nil); len(got) != 1 {
		t.Fatalf("after moving again = %v, want one notice", got)
	}
}

func TestWatcherIgnoresRestingAndGoneAgents(t *testing.T) {
	w := running()
	got := w.check([]snapshot{
		// Finished its turn: it is not expected to do anything until someone types.
		{id: "a", project: "x", state: "resting", last: noon.Add(-3 * time.Hour)},
		// Closed tab: the person did that on purpose, it is not an incident.
		{id: "b", project: "y", state: "working", gone: true, last: noon.Add(-20 * time.Minute)},
	}, noon, nil)
	if len(got) != 0 {
		t.Fatalf("check = %v, want silence", got)
	}
}

func TestWatcherIgnoresStaleSessionsAfterARestart(t *testing.T) {
	// The inbox is persisted, so a restart sees days of old sessions. Without the
	// age cutoff the first tick would be a flood of "没动静了".
	w := running()
	got := w.check([]snapshot{
		{id: "a", project: "x", state: "working", last: noon.Add(-3 * 24 * time.Hour)},
	}, noon, nil)
	if len(got) != 0 {
		t.Fatalf("check = %v, want silence for a three-day-old session", got)
	}
}

func TestWatcherNudgesAnUnansweredQuestion(t *testing.T) {
	w := running()
	got := w.check([]snapshot{{
		id: "a", project: "qi", state: "waiting", summary: "要我继续吗?",
		last: noon.Add(-15 * time.Minute),
	}}, noon, nil)
	if len(got) != 1 || !strings.Contains(got[0], "还在等你") {
		t.Fatalf("check = %v, want a nudge", got)
	}
}

func TestFailedNeedsALineToStartWithIt(t *testing.T) {
	// Agents talk about errors constantly; only a line that IS the error counts.
	for _, prose := range []string{
		"修好了这个 error,现在返回 429",
		"加了限速: 超了返回 429 且提示「你的答案仍保存在本机」",
		"这个 bug 的 fatal 后果是数据丢失",
		"",
	} {
		if failed(prose) {
			t.Errorf("failed(%q) = true, want false — that is prose, not a failure", prose)
		}
	}
	for _, real := range []string{
		"API Error: Connection error.",
		"没做完:\nfetch failed",
		"- panic: runtime error: index out of range",
		"Request timed out after 60s",
	} {
		if !failed(real) {
			t.Errorf("failed(%q) = false, want true", real)
		}
	}
}

func TestActivityOnlyAlarmsMidTurn(t *testing.T) {
	for _, ev := range []string{"PreToolUse", "PostToolUse", "UserPromptSubmit", "SessionStart"} {
		if activity(ev) != "working" {
			t.Errorf("activity(%s) = %q, want working", ev, activity(ev))
		}
	}
	for _, ev := range []string{"Stop", "SubagentStop", "SlashCommand"} {
		if activity(ev) != "resting" {
			t.Errorf("activity(%s) = %q, want resting", ev, activity(ev))
		}
	}
}

// screen returns a peekFunc serving fixed contents for any tty.
func screen(contents string) peekFunc { return func(string) string { return contents } }

func TestWatcherReadsTheScreenForANetworkRetry(t *testing.T) {
	// The line Claude Code prints while retrying fires no hook at all, so this is
	// the only way to know — and it beats waiting twelve minutes to guess.
	w := running()
	got := w.check([]snapshot{{
		id: "a", project: "edumind", state: "working", tty: "/dev/ttys001",
		last: noon.Add(-4 * time.Minute),
	}}, noon, screen("✻ Waiting for API response · will retry in 2m 35s · check your network"))
	if len(got) != 1 {
		t.Fatalf("check = %v, want one notice four minutes in", got)
	}
	if !strings.Contains(got[0], "网络") || !strings.Contains(got[0], "check your network") {
		t.Fatalf("notice = %q, want it to quote the screen", got[0])
	}
}

func TestWatcherStaysQuietWhileTheAgentIsBusy(t *testing.T) {
	// A twenty-minute build sits between one PreToolUse and one PostToolUse and
	// looks exactly like a crash in the feed. The screen says otherwise.
	w := running()
	got := w.check([]snapshot{{
		id: "a", project: "roma", state: "working", tty: "/dev/ttys002",
		last: noon.Add(-40 * time.Minute),
	}}, noon, screen("  Running… (esc to interrupt)"))
	if len(got) != 0 {
		t.Fatalf("check = %v, want silence while it is working", got)
	}
}

func TestWatcherReportsAPromptThatFiredNoHook(t *testing.T) {
	w := running()
	got := w.check([]snapshot{{
		id: "a", project: "qi", state: "working", tty: "/dev/ttys000",
		last: noon.Add(-5 * time.Minute),
	}}, noon, screen("Interrupted · What should Claude do instead?\n  (esc to interrupt)"))
	if len(got) != 1 || !strings.Contains(got[0], "等你回答") {
		t.Fatalf("check = %v, want the prompt reported", got)
	}
}

func TestReadScreenPrefersTroubleOverBusy(t *testing.T) {
	// A retrying tab still shows the interrupt hint; the trouble is the news.
	kind, line := readScreen("✻ Waiting for API response · will retry in 2m 35s\n  (esc to interrupt)")
	if kind != screenTrouble {
		t.Fatalf("kind = %v, want trouble", kind)
	}
	if strings.ContainsAny(line, "✻") || !strings.Contains(line, "Waiting for API response") {
		t.Fatalf("line = %q, want the spinner stripped and the text kept", line)
	}
}

func TestReadScreenSaysNothingAboutAnOrdinaryPrompt(t *testing.T) {
	if kind, _ := readScreen("❯ \n  1 CLAUDE.md | 7 MCPs\n"); kind != screenUnknown {
		t.Fatalf("kind = %v, want unknown", kind)
	}
}

func TestWatcherStaysQuietAboutASilenceItDidNotWitness(t *testing.T) {
	// A restart must not re-announce a question asked long before it. The daemon
	// was restarted eight times in half an hour and each one re-sent "还在等你"
	// for the same ninety-minute-old prompt.
	w := newWatcher()
	old := snapshot{id: "a", project: "superai-desktop", state: "waiting", last: noon.Add(-30 * time.Minute)}
	if got := w.check([]snapshot{old}, noon, nil); len(got) != 0 {
		t.Fatalf("check = %v, want silence: this watcher never saw the question asked", got)
	}
	// Once it says something new, the watcher is on the hook for it again.
	old.last = noon.Add(time.Minute)
	if got := w.check([]snapshot{old}, noon.Add(20*time.Minute), nil); len(got) != 1 {
		t.Fatalf("check = %v, want one notice for a silence that started on its watch", got)
	}
}

func TestWatcherKeepsStateWhenItStopsAtThePerTickCap(t *testing.T) {
	// Hitting the cap used to leave the remaining sessions unmarked, so their
	// "already said this" state was deleted and they alarmed again next tick.
	w := running()
	var sessions []snapshot
	for i := 0; i < w.limits.perTick+2; i++ {
		sessions = append(sessions, snapshot{
			id: fmt.Sprintf("s%d", i), project: "p", state: "waiting",
			last: noon.Add(-20 * time.Minute),
		})
	}
	// The cap spreads the notices over ticks; what must hold is that each session
	// is reported exactly once and then the whole thing goes quiet.
	total := 0
	for i := 0; i < 6; i++ {
		total += len(w.check(sessions, noon.Add(time.Duration(i)*time.Minute), nil))
	}
	if total != len(sessions) {
		t.Fatalf("%d notices for %d sessions — each should be reported exactly once", total, len(sessions))
	}
	if extra := w.check(sessions, noon.Add(10*time.Minute), nil); len(extra) != 0 {
		t.Fatalf("still talking: %v", extra)
	}
}

func TestWatcherDoesNotReplayAMuteOnResume(t *testing.T) {
	// Muting drops notices rather than saving them up, so resuming must not
	// deliver the mute's worth of them at once. An agent that fell quiet while
	// the user asked for quiet is still quiet afterwards, which would otherwise
	// look exactly like fresh news.
	w := running()
	quiet := snapshot{id: "a", project: "edumind", state: "waiting", last: noon}

	// Muted for an hour: the relay tells the watcher it was not looking.
	for i := 1; i <= 60; i++ {
		w.pause(noon.Add(time.Duration(i) * time.Minute))
	}
	// Back on. The question is an hour old, but it went quiet on nobody's watch.
	if got := w.check([]snapshot{quiet}, noon.Add(61*time.Minute), nil); len(got) != 0 {
		t.Fatalf("check = %v, want silence: that hour was muted, not missed", got)
	}
	// Something it says AFTER the mute is watched normally again.
	quiet.last = noon.Add(62 * time.Minute)
	if got := w.check([]snapshot{quiet}, noon.Add(80*time.Minute), nil); len(got) != 1 {
		t.Fatalf("check = %v, want one notice for a silence that began after the mute", got)
	}
}

func TestWatcherReportsScreenTroubleEvenAfterARestart(t *testing.T) {
	// The restart guard is about what is INFERRED from silence. Trouble read off
	// the screen is happening now, and suppressing it because the daemon was
	// restarted mid-retry is exactly how a network error goes unreported — the
	// daemon was restarted a dozen times in one afternoon.
	w := newWatcher() // fresh: it did not see this silence begin
	stuck := snapshot{
		id: "a", project: "edumind", state: "working", tty: "/dev/ttys001",
		last: noon.Add(-30 * time.Minute),
	}
	got := w.check([]snapshot{stuck}, noon,
		screen("✻ Waiting for API response · will retry in 2m 35s · check your network"))
	if len(got) != 1 || !strings.Contains(got[0], "check your network") {
		t.Fatalf("check = %v, want the on-screen trouble reported", got)
	}
}

func TestWatcherStillWithholdsGuessworkAfterARestart(t *testing.T) {
	// With nothing legible on screen there is only the silence, and this watcher
	// did not see it start.
	w := newWatcher()
	quiet := snapshot{
		id: "a", project: "edumind", state: "working", tty: "/dev/ttys001",
		last: noon.Add(-30 * time.Minute),
	}
	if got := w.check([]snapshot{quiet}, noon, screen("")); len(got) != 0 {
		t.Fatalf("check = %v, want silence: nothing on screen, and the silence was not witnessed", got)
	}
}

func TestReadScreenCatchesBothRetryPhrasings(t *testing.T) {
	// The binary prints both, and a list written from one screenshot knew one.
	for _, line := range []string{
		"✻ Waiting for API response · will retry in 2m 35s · check your network",
		"  API request failed, retrying in 8s…",
		"  Connection error",
		"  (request timed out)",
	} {
		if kind, _ := readScreen(line); kind != screenTrouble {
			t.Errorf("readScreen(%q) = %v, want trouble", line, kind)
		}
	}
}

func TestReadScreenIgnoresTroubleWordsInScrollback(t *testing.T) {
	// An agent's own output talks about retries; only the live status area at the
	// bottom of the screen is the agent telling you what it is doing now.
	var b strings.Builder
	b.WriteString("openclaw relay: channel refused a notice, retrying in 15s\n")
	b.WriteString("API Error: Connection error.\n")
	for i := 0; i < statusLines+4; i++ {
		b.WriteString(fmt.Sprintf("  ✓ Bash (%d)\n", i))
	}
	b.WriteString("❯ \n  1 CLAUDE.md | 7 MCPs\n")
	if kind, line := readScreen(b.String()); kind != screenUnknown {
		t.Fatalf("readScreen = %v (%q), want unknown: that text is history, not status", kind, line)
	}
}
