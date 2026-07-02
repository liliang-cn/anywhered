package termsession

import (
	"strings"
	"testing"
	"time"
)

func waitOutput(t *testing.T, s *Session, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(string(s.Scrollback()), want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("scrollback never contained %q, got %q", want, s.Scrollback())
}

func TestCreateListKill(t *testing.T) {
	m := NewManager()
	s, err := m.Create("echo term-hello", 24, 80)
	if err != nil {
		t.Fatal(err)
	}
	if list := m.List(); len(list) != 1 || list[0].ID != s.ID {
		t.Fatalf("unexpected list: %+v", list)
	}
	if err := m.Kill(s.ID); err != nil {
		t.Fatal(err)
	}
	if list := m.List(); len(list) != 0 {
		t.Fatalf("expected empty after kill: %+v", list)
	}
}

func TestScrollbackCapturesOutput(t *testing.T) {
	m := NewManager()
	s, err := m.Create("echo term-hello", 24, 80)
	if err != nil {
		t.Fatal(err)
	}
	waitOutput(t, s, "term-hello")
}

func TestBidirectionalInput(t *testing.T) {
	m := NewManager()
	// cat echoes back whatever we type into the PTY.
	s, err := m.Create("cat", 24, 80)
	if err != nil {
		t.Fatal(err)
	}
	_, out, cancel := s.SubscribeWithSnapshot()
	defer cancel()

	if err := s.Write([]byte("ping-pong\n")); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(3 * time.Second)
	var sb strings.Builder
	for {
		select {
		case chunk := <-out:
			sb.Write(chunk)
			if strings.Contains(sb.String(), "ping-pong") {
				return
			}
		case <-deadline:
			t.Fatalf("never saw echoed input, got %q", sb.String())
		}
	}
}
