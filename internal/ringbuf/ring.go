// Package ringbuf provides a fixed-capacity ring buffer of raw bytes, used for
// terminal scrollback by both agent runs and terminal sessions.
package ringbuf

import "sync"

// Ring is a fixed-capacity ring buffer. When full it drops the oldest bytes.
// Safe for concurrent use.
type Ring struct {
	mu   sync.Mutex
	buf  []byte
	size int
	full bool
	pos  int // next write position
}

func New(capacity int) *Ring {
	if capacity <= 0 {
		capacity = 1
	}
	return &Ring{buf: make([]byte, capacity), size: capacity}
}

func (r *Ring) Write(p []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(p) >= r.size {
		copy(r.buf, p[len(p)-r.size:])
		r.pos = 0
		r.full = true
		return
	}
	for _, b := range p {
		r.buf[r.pos] = b
		r.pos++
		if r.pos == r.size {
			r.pos = 0
			r.full = true
		}
	}
}

// Snapshot returns a copy of the current contents, oldest -> newest.
func (r *Ring) Snapshot() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.full {
		out := make([]byte, r.pos)
		copy(out, r.buf[:r.pos])
		return out
	}
	out := make([]byte, r.size)
	n := copy(out, r.buf[r.pos:])
	copy(out[n:], r.buf[:r.pos])
	return out
}
