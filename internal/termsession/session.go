// Package termsession provides long-lived, bidirectional PTY sessions — the
// Moshi-style terminal experience (free typing, tmux, etc.), alongside the
// structured agent runs in the orchestrator package. Unlike runtime.Run (run-
// to-completion, output-only), a Session accepts input and resize for the life
// of the process.
package termsession

import (
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"

	"github.com/liliang-cn/anywhered/internal/ringbuf"
)

const scrollbackBytes = 256 * 1024

// Session wraps a command running in a PTY. Output is mirrored to scrollback
// and fanned out to live subscribers; input and resize flow back to the PTY.
type Session struct {
	ID  string
	Cmd string

	ptmx *os.File
	cmd  *exec.Cmd
	ring *ringbuf.Ring

	mu      sync.Mutex
	subs    map[chan []byte]struct{}
	exited  bool
	closeMu sync.Once
}

func newSession(id, cmdline string, rows, cols int) (*Session, error) {
	if rows <= 0 {
		rows = 24
	}
	if cols <= 0 {
		cols = 80
	}
	c := exec.Command("/bin/sh", "-c", cmdline)
	// Advertise a capable terminal so shells/apps render correctly and don't
	// over-probe capabilities (which otherwise leaks query-response escape
	// sequences into the display).
	// A UTF-8 locale is essential: the daemon's launchd environment usually has
	// no LANG, so without this tmux/shells treat output as single-byte and mangle
	// CJK into tofu. en_US.UTF-8 sets UTF-8 encoding everywhere (locale-neutral
	// enough); LC_ALL forces it past any stray LC_*.
	c.Env = append(os.Environ(),
		"TERM=xterm-256color", "COLORTERM=truecolor",
		"LANG=en_US.UTF-8", "LC_ALL=en_US.UTF-8")
	// Start at the client's geometry so a program like tmux paints its first
	// frame at the right width — otherwise it draws at a default size then
	// reflows on the first resize, leaving ghosted lines on a small screen.
	ptmx, err := pty.StartWithSize(c, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
	if err != nil {
		return nil, err
	}
	s := &Session{
		ID:   id,
		Cmd:  cmdline,
		ptmx: ptmx,
		cmd:  c,
		ring: ringbuf.New(scrollbackBytes),
		subs: make(map[chan []byte]struct{}),
	}
	go s.readLoop()
	return s, nil
}

func (s *Session) readLoop() {
	buf := make([]byte, 4096)
	for {
		n, err := s.ptmx.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			// Append to scrollback and fan out under one lock so a subscriber
			// registered via SubscribeWithSnapshot sees every byte exactly once
			// (no gap, no duplicate at the snapshot boundary).
			s.mu.Lock()
			s.ring.Write(chunk)
			for ch := range s.subs {
				select {
				case ch <- chunk:
				default: // buffer full: drop (rare on LAN); a redraw resyncs
				}
			}
			s.mu.Unlock()
		}
		if err != nil {
			break
		}
	}
	s.mu.Lock()
	s.exited = true
	for ch := range s.subs {
		close(ch)
		delete(s.subs, ch)
	}
	s.mu.Unlock()
}

// SubscribeWithSnapshot atomically captures the current scrollback and registers
// a live subscriber, so the caller can replay the snapshot then stream the
// channel with no missing or duplicated bytes across the boundary.
func (s *Session) SubscribeWithSnapshot() (snapshot []byte, out <-chan []byte, cancel func()) {
	ch := make(chan []byte, 1024)
	s.mu.Lock()
	snap := s.ring.Snapshot()
	if s.exited {
		s.mu.Unlock()
		close(ch)
		return snap, ch, func() {}
	}
	s.subs[ch] = struct{}{}
	s.mu.Unlock()
	return snap, ch, func() {
		s.mu.Lock()
		if _, ok := s.subs[ch]; ok {
			delete(s.subs, ch)
			close(ch)
		}
		s.mu.Unlock()
	}
}

// Write sends bytes to the PTY (keyboard input).
func (s *Session) Write(p []byte) error {
	_, err := s.ptmx.Write(p)
	return err
}

func (s *Session) Resize(rows, cols int) error {
	return pty.Setsize(s.ptmx, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
}

func (s *Session) Scrollback() []byte { return s.ring.Snapshot() }

// IsTTYApp reports whether the session runs a full-screen TUI (tmux) — those
// don't replay cleanly from a wrapped scrollback ring and need a live redraw.
func (s *Session) IsTTYApp() bool { return strings.Contains(s.Cmd, "tmux") }

// NudgeRedraw briefly shrinks then restores the PTY height, which makes a TUI
// like tmux issue a full, clean repaint of the current screen (used instead of
// replaying a possibly-wrapped scrollback that would render garbled).
func (s *Session) NudgeRedraw() {
	rows, cols, err := pty.Getsize(s.ptmx)
	if err != nil || rows < 2 {
		return
	}
	_ = pty.Setsize(s.ptmx, &pty.Winsize{Rows: uint16(rows - 1), Cols: uint16(cols)})
	time.Sleep(80 * time.Millisecond)
	_ = pty.Setsize(s.ptmx, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
}

func (s *Session) State() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.exited {
		return "exited"
	}
	return "running"
}

func (s *Session) close() {
	s.closeMu.Do(func() {
		_ = s.ptmx.Close()
		if s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
	})
}
