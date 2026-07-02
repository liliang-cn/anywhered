package termsession

import (
	"fmt"
	"sync"
)

// Info is the listing DTO for clients.
type Info struct {
	ID    string `json:"id"`
	Cmd   string `json:"cmd"`
	State string `json:"state"`
}

// Manager owns all terminal sessions.
type Manager struct {
	mu       sync.Mutex
	sessions map[string]*Session
	counter  int
}

func NewManager() *Manager {
	return &Manager{sessions: make(map[string]*Session)}
}

// Create starts a new terminal session at the given geometry. Empty cmdline
// defaults to a login shell; rows/cols ≤ 0 fall back to a sane default.
func (m *Manager) Create(cmdline string, rows, cols int) (*Session, error) {
	if cmdline == "" {
		cmdline = "exec ${SHELL:-/bin/sh} -l"
	}
	m.mu.Lock()
	m.counter++
	id := fmt.Sprintf("t%d", m.counter)
	m.mu.Unlock()

	s, err := newSession(id, cmdline, rows, cols)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.sessions[id] = s
	m.mu.Unlock()
	return s, nil
}

func (m *Manager) Get(id string) (*Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	return s, ok
}

func (m *Manager) List() []Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Info, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, Info{ID: s.ID, Cmd: s.Cmd, State: s.State()})
	}
	return out
}

func (m *Manager) Kill(id string) error {
	m.mu.Lock()
	s, ok := m.sessions[id]
	if ok {
		delete(m.sessions, id)
	}
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("terminal session %s not found", id)
	}
	s.close()
	return nil
}
