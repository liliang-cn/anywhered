package checkpoints

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestOpenAndResolveRoundTrip(t *testing.T) {
	r := New()
	ch, err := r.Open(Pending{CheckpointID: "ck-1", RunID: "run-a", Stage: "review"})
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		time.Sleep(10 * time.Millisecond)
		if err := r.Resolve("ck-1", Response{"approved": true}); err != nil {
			t.Errorf("resolve: %v", err)
		}
	}()

	select {
	case resp := <-ch:
		if approved, _ := resp["approved"].(bool); !approved {
			t.Errorf("want approved=true, got %v", resp)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for response")
	}
}

func TestAwaitWithContextCancel(t *testing.T) {
	r := New()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()

	_, err := r.Await(ctx, Pending{CheckpointID: "ck-2", RunID: "run-b", Stage: "x"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	// Pending list should not still contain ck-2 (Await defers Cancel).
	if got := r.PendingForRun("run-b"); len(got) != 0 {
		t.Errorf("pending should be cleaned up after cancel, got %v", got)
	}
}

func TestResolveUnknown(t *testing.T) {
	r := New()
	if err := r.Resolve("nope", Response{}); !errors.Is(err, ErrUnknownCheckpoint) {
		t.Errorf("want ErrUnknownCheckpoint, got %v", err)
	}
}

func TestDuplicateOpenRejected(t *testing.T) {
	r := New()
	if _, err := r.Open(Pending{CheckpointID: "x", RunID: "r"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Open(Pending{CheckpointID: "x", RunID: "r"}); !errors.Is(err, ErrDuplicateID) {
		t.Errorf("want ErrDuplicateID, got %v", err)
	}
}

func TestPendingForRunIsolatesByRunID(t *testing.T) {
	r := New()
	_, _ = r.Open(Pending{CheckpointID: "a", RunID: "r1", Stage: "x"})
	_, _ = r.Open(Pending{CheckpointID: "b", RunID: "r1", Stage: "y"})
	_, _ = r.Open(Pending{CheckpointID: "c", RunID: "r2", Stage: "z"})

	if got := r.PendingForRun("r1"); len(got) != 2 {
		t.Errorf("want 2 pending for r1, got %d", len(got))
	}
	if got := r.PendingForRun("r2"); len(got) != 1 {
		t.Errorf("want 1 pending for r2, got %d", len(got))
	}
	if got := r.PendingForRun("nobody"); len(got) != 0 {
		t.Errorf("want 0 pending for unknown run, got %d", len(got))
	}
}

func TestConcurrentResolveDoesNotPanic(t *testing.T) {
	// Sanity: many checkpoints + concurrent resolve from many goroutines.
	r := New()
	const n = 50
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		id := string(rune('A'+i%26)) + string(rune('a'+i%26)) + string(rune('0'+i%10))
		// Ensure uniqueness with a per-i suffix
		id = id + "-" + itoa(i)
		ch, err := r.Open(Pending{CheckpointID: id, RunID: "concurrent"})
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func(id string, ch <-chan Response) {
			defer wg.Done()
			<-ch
		}(id, ch)
		go func(id string) {
			if err := r.Resolve(id, Response{"ok": true}); err != nil {
				t.Errorf("resolve %s: %v", id, err)
			}
		}(id)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("concurrent resolves did not complete")
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}
