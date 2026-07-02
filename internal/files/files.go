// Package files provides minimal filesystem browse/transfer for the daemon.
// The machine belongs to the operator (reached over their own SSH tunnel), so
// paths are not sandboxed — list/read/write operate on absolute or ~-relative
// paths anywhere the daemon's user can reach.
package files

import (
	"crypto/rand"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// SaveUpload writes uploaded bytes (e.g. a pasted image) to ~/.anywhere/uploads
// and returns the absolute path, so an agent prompt can reference it (Claude can
// Read it). ext should include the dot, e.g. ".png".
func SaveUpload(data []byte, ext string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".anywhere", "uploads")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	var b [6]byte
	_, _ = rand.Read(b[:])
	if ext == "" {
		ext = ".png"
	}
	p := filepath.Join(dir, "img-"+hex.EncodeToString(b[:])+ext)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		return "", err
	}
	return p, nil
}

// MaxReadBytes caps a single read so a curious client can't pull a huge file
// into memory in one shot.
const MaxReadBytes = 10 * 1024 * 1024

// Entry is one directory listing item.
type Entry struct {
	Name  string `json:"name"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
}

// expand resolves "" to the home dir and a leading ~ to the home dir.
func expand(path string) (string, error) {
	if path == "" {
		return os.UserHomeDir()
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, strings.TrimPrefix(path, "~")), nil
	}
	return path, nil
}

// List returns the resolved absolute path and its directory entries.
func List(path string) (string, []Entry, error) {
	abs, err := expand(path)
	if err != nil {
		return "", nil, err
	}
	des, err := os.ReadDir(abs)
	if err != nil {
		return abs, nil, err
	}
	out := make([]Entry, 0, len(des))
	for _, de := range des {
		var size int64
		if info, ierr := de.Info(); ierr == nil {
			size = info.Size()
		}
		out = append(out, Entry{Name: de.Name(), IsDir: de.IsDir(), Size: size})
	}
	return abs, out, nil
}

// Read returns up to MaxReadBytes of a file plus a truncated flag.
func Read(path string) ([]byte, bool, error) {
	abs, err := expand(path)
	if err != nil {
		return nil, false, err
	}
	f, err := os.Open(abs)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxReadBytes+1))
	if err != nil {
		return nil, false, err
	}
	truncated := int64(len(data)) > MaxReadBytes
	if truncated {
		data = data[:MaxReadBytes]
	}
	return data, truncated, nil
}

// Write creates parent dirs and writes data to the file.
func Write(path string, data []byte) error {
	abs, err := expand(path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	return os.WriteFile(abs, data, 0o644)
}
