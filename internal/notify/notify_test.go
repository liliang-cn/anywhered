package notify

import (
	"testing"
	"time"
)

func TestActiveWhenEnabled(t *testing.T) {
	if !(State{Enabled: true}).Active(time.Now()) {
		t.Fatal("enabled must be active")
	}
}

func TestMutedIndefinitelyStaysMuted(t *testing.T) {
	s := State{}
	if s.Active(time.Now().Add(100 * time.Hour)) {
		t.Fatal("a mute with no deadline must not lapse on its own")
	}
}

func TestMutedWithADeadlineExpires(t *testing.T) {
	// A forgotten "quiet for 30 minutes" must not silence everything for good.
	now := time.Now()
	s := State{Until: now.Add(30 * time.Minute)}
	if s.Active(now) {
		t.Fatal("must stay quiet before the deadline")
	}
	if !s.Active(now.Add(31 * time.Minute)) {
		t.Fatal("must come back by itself after the deadline")
	}
}
