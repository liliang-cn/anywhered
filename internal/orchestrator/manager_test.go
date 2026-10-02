package orchestrator

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/liliang-cn/agentexec"
	"github.com/liliang-cn/anywhered/internal/events"
)

// fakeProvider runs a fast shell command and emits one structured event per
// chunk, so tests don't pay the echo provider's built-in sleep.
type fakeProvider struct{ script string }

func (fakeProvider) Name() string { return "fake" }
func (fakeProvider) Capabilities() agentexec.Capabilities {
	return agentexec.Capabilities{SupportsPTY: true}
}
func (p fakeProvider) NewSession() agentexec.Session { return &fakeSession{script: p.script} }

type fakeSession struct{ script string }

func (s *fakeSession) BuildCommand(ctx context.Context, req agentexec.Request) (agentexec.CommandSpec, error) {
	return agentexec.CommandSpec{Argv: []string{"/bin/sh", "-c", s.script}}, nil
}
func (s *fakeSession) ParseChunk(chunk []byte) ([]agentexec.Event, error) {
	return []agentexec.Event{{Type: events.TypeAgentMessage, Payload: map[string]any{"text": string(chunk)}}}, nil
}
func (s *fakeSession) Finalize(ctx context.Context, full []byte, exit int) (agentexec.Result, []agentexec.Event, error) {
	return agentexec.Result{ExitCode: exit, Summary: "done"}, nil, nil
}
func (s *fakeSession) SessionID() string { return "" }

func newTestManager(script string) *Manager {
	reg := agentexec.NewRegistry()
	reg.Register(fakeProvider{script: script})
	return NewManager(reg, events.NewBus(), nil, nil)
}

func waitState(t *testing.T, run *Run, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if run.State() == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("run state never reached %q, stuck at %q", want, run.State())
}

func TestCreateUnknownProvider(t *testing.T) {
	m := newTestManager("true")
	if _, err := m.Create("nope", "hi", t.TempDir()); err == nil {
		t.Fatal("expected error for unknown provider")
	}
}

func TestRunCompletesWithEventsAndScrollback(t *testing.T) {
	m := newTestManager("echo hello-anywhere")
	run, err := m.Create("fake", "world", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, run, StateCompleted)

	// scrollback captured raw output
	if sb := string(run.Scrollback()); !strings.Contains(sb, "hello-anywhere") {
		t.Fatalf("scrollback missing output: %q", sb)
	}

	// event log has run.started, agent.message, run.completed
	var started, msg, completed bool
	for _, e := range run.EventsSince(0) {
		switch e.Type {
		case events.TypeRunStarted:
			started = true
		case events.TypeAgentMessage:
			msg = true
		case events.TypeRunCompleted:
			completed = true
		}
	}
	if !started || !msg || !completed {
		t.Fatalf("missing events: started=%v msg=%v completed=%v", started, msg, completed)
	}
}

func TestListAndGet(t *testing.T) {
	m := newTestManager("echo hi")
	run, _ := m.Create("fake", "p", t.TempDir())
	waitState(t, run, StateCompleted)

	if _, ok := m.Get(run.ID); !ok {
		t.Fatal("Get should find the run")
	}
	list := m.List()
	if len(list) != 1 || list[0].ID != run.ID {
		t.Fatalf("unexpected list: %+v", list)
	}
}

func TestLiveEventSubscription(t *testing.T) {
	m := newTestManager("echo streamed-line; sleep 0.2")
	ch, cancel := m.Bus().Subscribe("r1", 64) // first run will be r1
	defer cancel()

	run, err := m.Create("fake", "x", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if run.ID != "r1" {
		t.Fatalf("expected first run id r1, got %s", run.ID)
	}

	deadline := time.After(5 * time.Second)
	for {
		select {
		case e := <-ch:
			if e.Type == events.TypeAgentMessage && strings.Contains(toText(e.Payload), "streamed-line") {
				return
			}
		case <-deadline:
			t.Fatal("never received streamed agent.message over the bus")
		}
	}
}

func toText(p map[string]any) string {
	if p == nil {
		return ""
	}
	if s, ok := p["text"].(string); ok {
		return s
	}
	return ""
}
