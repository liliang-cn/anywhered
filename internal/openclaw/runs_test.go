package openclaw

import (
	"github.com/liliang-cn/anywhered/internal/inbox"

	"strings"
	"testing"
	"time"
)

func TestFromRunSpeaksTheHookVocabulary(t *testing.T) {
	cases := []struct {
		typ, wantType, wantText, wantSummary string
		payload                              map[string]any
	}{
		{"run.started", "SessionStart", "", "fix the tests", nil},
		{"run.completed", "Stop", "all green", "", map[string]any{"summary": "all green"}},
		{"run.failed", "StopFailure", "LLM not set", "", map[string]any{"summary": "LLM not set"}},
		// No summary: the CLI never got to speak, so the error is the account.
		{"run.failed", "StopFailure", "exec: not found", "", map[string]any{"error": "exec: not found"}},
		{"human_input_required", "human_input_required", "", "approve rm?", map[string]any{"summary": "approve rm?"}},
	}
	for _, c := range cases {
		ev, ok := FromRun("r7", "kimi", "/w/edumind", "fix the tests", c.typ, c.payload)
		if !ok {
			t.Fatalf("%s: not converted", c.typ)
		}
		if ev.Type != c.wantType || ev.Text != c.wantText || ev.Summary != c.wantSummary {
			t.Errorf("%s: got type=%q text=%q summary=%q", c.typ, ev.Type, ev.Text, ev.Summary)
		}
		if ev.SessionID != "r7" || ev.Agent != "kimi" || ev.Cwd != "/w/edumind" {
			t.Errorf("%s: lost its identity: %+v", c.typ, ev)
		}
	}
}

// The stream between start and finish is not a notice.
func TestFromRunIgnoresChatter(t *testing.T) {
	for _, typ := range []string{"agent.message", "agent.tool_call", "terminal.output", "run.cancelled"} {
		if _, ok := FromRun("r1", "kimi", "/w", "p", typ, nil); ok {
			t.Errorf("%s was turned into a notice", typ)
		}
	}
}

// A failed run must read as a failure in chat even when its text has none of
// the words failed() looks for — "LLM not set" does not start with "error".
func TestAFailedRunIsAnnouncedAsAFailure(t *testing.T) {
	r := NewRelay(&Config{}, nil)
	ev, _ := FromRun("r3", "kimi", "/w/edumind", "p", "run.failed", map[string]any{"summary": "LLM not set"})
	msg := r.announce(ev)
	if !strings.HasPrefix(msg, "⚠️ 出错") {
		t.Fatalf("announced as %q", msg)
	}
	if !strings.Contains(msg, "edumind · Kimi") || !strings.Contains(msg, "LLM not set") {
		t.Fatalf("missing project, agent or reason: %q", msg)
	}
}

// Feed is called from a run's goroutine and must not stall it when the chat
// channel is down and nobody is draining.
func TestFeedNeverBlocks(t *testing.T) {
	r := NewRelay(&Config{}, nil)
	done := make(chan struct{})
	go func() {
		for i := 0; i < fedDepth*2; i++ {
			r.Feed(fedEvent("r1"))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Feed blocked with no reader")
	}
}

func fedEvent(id string) (ev inbox.Event) {
	e, _ := FromRun(id, "pi", "/w", "p", "run.completed", map[string]any{"summary": "ok"})
	return e
}
