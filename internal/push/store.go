package push

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// DeviceStore persists registered APNs device tokens to a JSON file.
type DeviceStore struct {
	path   string
	mu     sync.Mutex
	tokens map[string]struct{}
}

func LoadDeviceStore(path string) (*DeviceStore, error) {
	s := &DeviceStore{path: path, tokens: make(map[string]struct{})}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var list []string
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	for _, t := range list {
		s.tokens[t] = struct{}{}
	}
	return s, nil
}

func (s *DeviceStore) Add(token string) error {
	s.mu.Lock()
	s.tokens[token] = struct{}{}
	s.mu.Unlock()
	return s.save()
}

func (s *DeviceStore) Remove(token string) error {
	s.mu.Lock()
	delete(s.tokens, token)
	s.mu.Unlock()
	return s.save()
}

func (s *DeviceStore) List() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.tokens))
	for t := range s.tokens {
		out = append(out, t)
	}
	return out
}

func (s *DeviceStore) save() error {
	s.mu.Lock()
	list := make([]string, 0, len(s.tokens))
	for t := range s.tokens {
		list = append(list, t)
	}
	path := s.path
	s.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}
