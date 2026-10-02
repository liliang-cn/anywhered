package orchestrator

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/liliang-cn/agentexec"
	"github.com/liliang-cn/anywhered/internal/events"
)

// silentFailure behaves like kimi with no model configured: it prints a line,
// exits 0, and its provider's verdict is that the turn failed.
type silentFailure struct{}

func (silentFailure) Name() string { return "silent" }
func (silentFailure) Capabilities() agentexec.Capabilities {
	return agentexec.Capabilities{SupportsPTY: true}
}
func (silentFailure) NewSession() agentexec.Session { return &silentSession{} }

type silentSession struct{}

func (*silentSession) BuildCommand(context.Context, agentexec.Request) (agentexec.CommandSpec, error) {
	return agentexec.CommandSpec{Argv: []string{"/bin/sh", "-c", "echo 'LLM not set'"}}, nil
}
func (*silentSession) ParseChunk([]byte) ([]agentexec.Event, error) { return nil, nil }
func (*silentSession) Finalize(_ context.Context, _ []byte, exit int) (agentexec.Result, []agentexec.Event, error) {
	return agentexec.Result{ExitCode: exit, Failed: true, Summary: "LLM not set"}, nil, nil
}
func (*silentSession) SessionID() string { return "" }

// recorder collects lifecycle callbacks.
type recorder struct {
	mu   sync.Mutex
	seen []string
	last map[string]any
}

func (r *recorder) record(_ RunInfo, typ string, payload map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = append(r.seen, typ)
	r.last = payload
}

func (r *recorder) waitFor(t *testing.T, n int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		got := append([]string(nil), r.seen...)
		r.mu.Unlock()
		if len(got) >= n {
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("lifecycle saw %v, wanted %d moments", r.seen, n)
	return nil
}

// A provider that says the turn failed must fail the run even though the
// process exited 0. Before, this was reported as "任务完成 ✅".
func TestAProviderVerdictOfFailureFailsTheRun(t *testing.T) {
	reg := agentexec.NewRegistry()
	reg.Register(silentFailure{})
	m := NewManager(reg, events.NewBus(), nil, nil)
	var rec recorder
	m.SetLifecycle(rec.record)

	run, err := m.Create("silent", "do it", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, run, StateFailed)

	got := rec.waitFor(t, 2)
	if got[0] != events.TypeRunStarted || got[len(got)-1] != events.TypeRunFailed {
		t.Fatalf("lifecycle = %v, want started then failed", got)
	}
	if s, _ := rec.last["summary"].(string); s != "LLM not set" {
		t.Fatalf("failure summary = %q, want the provider's reason", s)
	}
}

// Only the moments a person is told about reach the lifecycle; the message
// stream in between does not, or a chat would get one notice per chunk.
func TestLifecycleCarriesOnlyTheMomentsWorthTelling(t *testing.T) {
	m := newTestManager("echo one; echo two")
	var rec recorder
	m.SetLifecycle(rec.record)

	run, err := m.Create("fake", "hi", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, run, StateCompleted)
	got := rec.waitFor(t, 2)
	want := []string{events.TypeRunStarted, events.TypeRunCompleted}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("lifecycle = %v, want %v", got, want)
	}
}
