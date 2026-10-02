// Package notify records whether the daemon may speak into a chat channel.
//
// The switch lives in a file (~/.anywhere/notify) rather than in memory for the
// same reason ~/.anywhere/reply-wait does: it has to survive a daemon restart,
// and it has to be changeable from outside the process — the MCP server that
// serves "别吵我" runs as its own process.
//
// Muting DROPS notices rather than queueing them. Being told to stay quiet for
// an hour and then delivering the hour's backlog is not what anyone means by it;
// nothing is lost either way, since every event stays in the inbox and the app.
package notify

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/liliang-cn/anywhered/internal/config"
)

// FileName is the switch's name inside the config directory.
const FileName = "notify"

// State is the stored switch.
type State struct {
	Enabled bool      `json:"enabled"`
	Until   time.Time `json:"until,omitempty"` // when muting lapses; zero means "until told otherwise"
}

// Active reports whether a notice may be sent now. A mute with a deadline
// expires on its own, so a forgotten "quiet for 30 minutes" cannot silence
// everything for good.
func (s State) Active(now time.Time) bool {
	if s.Enabled {
		return true
	}
	return !s.Until.IsZero() && now.After(s.Until)
}

// Load reads the switch. Anything unreadable or unrecognised counts as enabled:
// a corrupt file must not silently cost every notification.
func Load() State {
	path, err := filePath()
	if err != nil {
		return State{Enabled: true}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return State{Enabled: true}
	}
	raw := strings.TrimSpace(string(data))
	switch strings.ToLower(raw) {
	case "", "on", "yes", "true", "1":
		return State{Enabled: true}
	case "off", "no", "false", "0":
		return State{}
	}
	if until, perr := time.Parse(time.RFC3339, raw); perr == nil {
		return State{Until: until}
	}
	return State{Enabled: true}
}

// Save writes the switch.
func Save(s State) error {
	path, err := filePath()
	if err != nil {
		return err
	}
	body := "on"
	switch {
	case s.Enabled:
	case !s.Until.IsZero():
		body = s.Until.Format(time.RFC3339)
	default:
		body = "off"
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(body+"\n"), 0o644)
}

func filePath() (string, error) {
	dir, err := config.DefaultDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, FileName), nil
}
