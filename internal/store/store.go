// Package store persists agent runs to disk so they survive daemon restarts.
// Layout: <dir>/<runID>/{meta.json, events.jsonl, scrollback.bin}. A live
// process cannot survive a restart, so persistence is read-only history:
// metadata, the structured event log, and the terminal scrollback.
package store

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/liliang-cn/anywhered/internal/events"
)

// RunRecord is the persisted metadata for one run.
type RunRecord struct {
	ID        string    `json:"id"`
	Provider  string    `json:"provider"`
	Prompt    string    `json:"prompt"`
	Cwd       string    `json:"cwd"`
	State     string    `json:"state"`
	SessionID string    `json:"session_id,omitempty"` // provider session id for --resume
	CreatedAt time.Time `json:"created_at"`
}

// LoadedRun bundles everything persisted for one run.
type LoadedRun struct {
	Meta       RunRecord
	Events     []events.Event
	Scrollback []byte
}

// Store is a filesystem-backed run store. Safe for concurrent use.
type Store struct {
	dir string
	mu  sync.Mutex
}

func New(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
}

func (s *Store) runDir(id string) string { return filepath.Join(s.dir, id) }

// Delete removes a run's persisted directory (meta, events, scrollback).
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return os.RemoveAll(s.runDir(id))
}

// SaveMeta writes (or overwrites) a run's metadata.
func (s *Store) SaveMeta(r RunRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.runDir(r.ID)
	if err := os.MkdirAll(d, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(d, "meta.json"), data, 0o600)
}

// AppendEvent appends one event to a run's JSONL event log.
func (s *Store) AppendEvent(runID string, e events.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.runDir(runID)
	if err := os.MkdirAll(d, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(d, "events.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	return err
}

// SaveScrollback writes the run's raw terminal buffer.
func (s *Store) SaveScrollback(runID string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.runDir(runID)
	if err := os.MkdirAll(d, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(d, "scrollback.bin"), data, 0o600)
}

// LoadAll reads every persisted run. Missing/corrupt sub-files are skipped, not
// fatal, so one bad run can't block startup.
func (s *Store) LoadAll() ([]LoadedRun, error) {
	entries, err := os.ReadDir(s.dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []LoadedRun
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		id := e.Name()
		metaData, err := os.ReadFile(filepath.Join(s.runDir(id), "meta.json"))
		if err != nil {
			continue
		}
		var meta RunRecord
		if err := json.Unmarshal(metaData, &meta); err != nil {
			continue
		}
		lr := LoadedRun{Meta: meta, Events: s.readEvents(id)}
		if sb, err := os.ReadFile(filepath.Join(s.runDir(id), "scrollback.bin")); err == nil {
			lr.Scrollback = sb
		}
		out = append(out, lr)
	}
	return out, nil
}

func (s *Store) readEvents(id string) []events.Event {
	f, err := os.Open(filepath.Join(s.runDir(id), "events.jsonl"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var evs []events.Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024) // allow long event lines
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var ev events.Event
		if json.Unmarshal(line, &ev) == nil {
			evs = append(evs, ev)
		}
	}
	return evs
}
