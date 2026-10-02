package openclaw

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/liliang-cn/anywhered/internal/inbox"
)

func TestAnnounceSlashCommand(t *testing.T) {
	// A bare command has nothing to say beyond its own name — /compact ends no
	// turn, so this notice is the only thing chat ever sees of it.
	r := &Relay{}
	ev := inbox.Event{Type: "SlashCommand", Tool: "/compact", Summary: "/compact", Cwd: "/Users/x/roma"}
	if got, want := r.announce(ev), "⌘ /compact [roma]"; got != want {
		t.Fatalf("announce = %q, want %q", got, want)
	}
}

func TestAnnounceSlashCommandKeepsArguments(t *testing.T) {
	r := &Relay{}
	ev := inbox.Event{
		Type:    "SlashCommand",
		Tool:    "/commit",
		Summary: "/commit 只提交我改的文件",
		Text:    "/commit 只提交我改的文件",
		Cwd:     "/Users/x/anywhere",
	}
	got := r.announce(ev)
	want := "⌘ /commit [anywhere]\n\n只提交我改的文件"
	if got != want {
		t.Fatalf("announce = %q, want %q", got, want)
	}
}

func TestAnnounceDoesNotClaimSuccessOnStop(t *testing.T) {
	// The header is written before anything reads the reply, so it cannot know
	// whether the work happened. Here the agent is saying it did NOT do it.
	r := &Relay{}
	ev := inbox.Event{Type: "Stop", Text: "没做。现状确认如下: …", Cwd: "/Users/x/edumind"}
	got := r.announce(ev)
	for _, claim := range []string{"干完", "完成", "成功", "✅"} {
		if strings.Contains(got, claim) {
			t.Fatalf("announce = %q, must not assert a result (%q)", got, claim)
		}
	}
	if !strings.Contains(got, "[edumind]") || !strings.Contains(got, "没做") {
		t.Fatalf("announce = %q, want the project and the agent's own words", got)
	}
}

func TestAnnounceIgnoresOrdinaryPrompts(t *testing.T) {
	// Relaying every prompt would echo the user's own typing back at them.
	r := &Relay{}
	ev := inbox.Event{Type: "UserPromptSubmit", Summary: "you: 继续做"}
	if got := r.announce(ev); got != "" {
		t.Fatalf("announce = %q, want \"\"", got)
	}
}

func TestForChatKeepsFormatting(t *testing.T) {
	// Chat clients render markdown, so structure must survive: flattening it
	// would throw away what makes a long reply readable.
	in := "## 结论\n\n- **要点**: 用 `cc` 触发\n"
	want := "## 结论\n\n- **要点**: 用 `cc` 触发"
	if got := forChat(in); got != want {
		t.Fatalf("forChat = %q, want %q", got, want)
	}
}

func TestForChatClosesTruncatedFence(t *testing.T) {
	// Truncation can cut mid-block; an unclosed fence would render everything
	// after it as one code blob.
	got := forChat("实测:\n```\n$ make check")
	if !strings.HasSuffix(got, "\n```") {
		t.Fatalf("forChat left the fence open: %q", got)
	}
	if countFences(got)%2 != 0 {
		t.Fatalf("fences still unbalanced: %q", got)
	}
}

func TestForChatLeavesBalancedFencesAlone(t *testing.T) {
	in := "跑一下:\n```\n$ make check\n```\n完成。"
	if got := forChat(in); got != in {
		t.Fatalf("forChat = %q, want unchanged", got)
	}
}

func TestTruncateCountsRunes(t *testing.T) {
	if got := truncate("中文中文中文", 3); got != "中文中…" {
		t.Fatalf("truncate = %q", got)
	}
	if got := truncate("短", 10); got != "短" {
		t.Fatalf("truncate = %q, want unchanged", got)
	}
}

func TestLabelNamesTheAgent(t *testing.T) {
	// More than one kind of agent reports here, so "roma said X" is ambiguous
	// without it — and the wire identifier is not what a person should read.
	cases := map[[2]string]string{
		{"claude-code", "/Users/x/edumind"}: "edumind · Claude Code",
		{"codex", "/Users/x/qi"}:            "qi · Codex",
		{"", "/Users/x/roma"}:               "roma",
		// An agent nobody has named yet is still identifiable.
		{"newthing", "/Users/x/roma"}: "roma · newthing",
	}
	for in, want := range cases {
		if got := label(in[0], in[1]); got != want {
			t.Errorf("label(%q, %q) = %q, want %q", in[0], in[1], got, want)
		}
	}
}

// fakeChannel refuses the first n sends, then accepts everything.
func fakeChannel(refuseFirst int) (sendFunc, *[]string) {
	var got []string
	n := 0
	return func(_ context.Context, _, text string) error {
		n++
		if n <= refuseFirst {
			return errors.New("sendMessage ret=-2 errmsg=prepare failed")
		}
		got = append(got, text)
		return nil
	}, &got
}

func TestOutboxKeepsARefusedNotice(t *testing.T) {
	// The channel refusing is not the notice being undeliverable. Dropping it is
	// how notifications went missing.
	send, got := fakeChannel(3)
	var o outbox
	now := time.Now()
	o.add("💬 回复 [edumind]", now)
	o.flush(context.Background(), send, "key", now)
	if len(*got) != 0 || len(o.pending) != 1 {
		t.Fatalf("after refusal: sent=%v pending=%d, want the notice still queued", *got, len(o.pending))
	}
	// Refusals keep coming; it keeps waiting.
	for i := 1; i <= 2; i++ {
		o.flush(context.Background(), send, "key", now.Add(time.Duration(i)*time.Minute))
	}
	if len(*got) != 0 {
		t.Fatalf("sent=%v, want nothing through yet", *got)
	}
	// Channel recovers.
	o.flush(context.Background(), send, "key", now.Add(10*time.Minute))
	if len(*got) != 1 || (*got)[0] != "💬 回复 [edumind]" {
		t.Fatalf("sent=%v, want the notice delivered once the channel came back", *got)
	}
	if len(o.pending) != 0 {
		t.Fatalf("pending=%d, want drained", len(o.pending))
	}
}

func TestOutboxHoldsOffUntilTheBackoffExpires(t *testing.T) {
	send, got := fakeChannel(1)
	var o outbox
	now := time.Now()
	o.add("one", now)
	o.flush(context.Background(), send, "key", now) // refused, backs off
	o.flush(context.Background(), send, "key", now) // too soon: must not hammer
	if len(*got) != 0 {
		t.Fatalf("sent=%v, want the retry deferred", *got)
	}
	o.flush(context.Background(), send, "key", now.Add(outboxFirstBackoff))
	if len(*got) != 1 {
		t.Fatalf("sent=%v, want delivery after the backoff", *got)
	}
}

func TestOutboxPreservesOrder(t *testing.T) {
	// An answer arriving before the question it answers reads as nonsense.
	send, got := fakeChannel(1)
	var o outbox
	now := time.Now()
	o.add("first", now)
	o.add("second", now)
	o.flush(context.Background(), send, "key", now) // "first" refused
	o.flush(context.Background(), send, "key", now.Add(time.Minute))
	if len(*got) != 2 || (*got)[0] != "first" || (*got)[1] != "second" {
		t.Fatalf("sent=%v, want first then second", *got)
	}
}

func TestOutboxDropsOldestWhenFull(t *testing.T) {
	// A channel that never comes back must not grow the queue without bound;
	// the newest state is what someone reading later wants.
	var o outbox
	for i := 0; i < outboxDepth+5; i++ {
		o.add(fmt.Sprintf("n%d", i), time.Now())
	}
	if len(o.pending) != outboxDepth {
		t.Fatalf("pending=%d, want capped at %d", len(o.pending), outboxDepth)
	}
	if o.pending[len(o.pending)-1].text != fmt.Sprintf("n%d", outboxDepth+4) {
		t.Fatalf("tail=%q, want the newest kept", o.pending[len(o.pending)-1].text)
	}
}

func TestOutboxDropsStaleNotices(t *testing.T) {
	// Observed for real: the channel refused for minutes and forty-three notices
	// banked up. Delivering them all on recovery is a wall of "turn complete" for
	// turns that finished half an hour ago — waiting is right, waiting forever is
	// not, and the events are still in the app.
	send, got := fakeChannel(1)
	var o outbox
	now := time.Now()
	o.add("old news", now)
	o.flush(context.Background(), send, "key", now) // refused; it waits
	if len(o.pending) != 1 {
		t.Fatalf("pending=%d, want it queued", len(o.pending))
	}
	o.flush(context.Background(), send, "key", now.Add(outboxStale+time.Minute))
	if len(*got) != 0 {
		t.Fatalf("sent=%v, want the stale notice dropped rather than delivered late", *got)
	}
	if len(o.pending) != 0 {
		t.Fatalf("pending=%d, want the queue cleared of stale notices", len(o.pending))
	}
}

func TestOutboxKeepsFreshNoticesWhileDroppingStaleOnes(t *testing.T) {
	send, got := fakeChannel(1)
	var o outbox
	now := time.Now()
	o.add("stale", now)
	o.add("fresh", now.Add(outboxStale))
	o.flush(context.Background(), send, "key", now) // refused
	o.flush(context.Background(), send, "key", now.Add(outboxStale+time.Second))
	if len(*got) != 1 || (*got)[0] != "fresh" {
		t.Fatalf("sent=%v, want only the fresh notice", *got)
	}
}
