package store

import (
	"testing"
	"time"

	"github.com/liliang-cn/anywhered/internal/events"
)

func TestSaveAndLoad(t *testing.T) {
	st, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	meta := RunRecord{ID: "r1", Provider: "echo", Prompt: "hi", Cwd: "/tmp", State: "running", CreatedAt: time.Unix(1000, 0)}
	if err := st.SaveMeta(meta); err != nil {
		t.Fatal(err)
	}
	must(t, st.AppendEvent("r1", events.Event{RunID: "r1", Seq: 1, Type: events.TypeRunStarted}))
	must(t, st.AppendEvent("r1", events.Event{RunID: "r1", Seq: 2, Type: events.TypeAgentMessage, Payload: map[string]any{"text": "hello"}}))
	must(t, st.SaveScrollback("r1", []byte("terminal bytes")))

	// overwrite meta with terminal state
	meta.State = "completed"
	must(t, st.SaveMeta(meta))

	loaded, err := st.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 {
		t.Fatalf("want 1 run, got %d", len(loaded))
	}
	lr := loaded[0]
	if lr.Meta.State != "completed" || lr.Meta.Provider != "echo" {
		t.Fatalf("bad meta: %+v", lr.Meta)
	}
	if len(lr.Events) != 2 || lr.Events[1].Type != events.TypeAgentMessage {
		t.Fatalf("bad events: %+v", lr.Events)
	}
	if string(lr.Scrollback) != "terminal bytes" {
		t.Fatalf("bad scrollback: %q", lr.Scrollback)
	}
}

func TestLoadAllEmpty(t *testing.T) {
	st, _ := New(t.TempDir())
	loaded, err := st.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 0 {
		t.Fatalf("want 0, got %d", len(loaded))
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
