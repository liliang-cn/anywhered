package server

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/liliang-cn/anywhered/internal/notify"
)

// handleNotify reads or sets whether the daemon may post notices into a chat
// channel. GET reports the switch; POST changes it.
//
//	{"action": "off", "minutes": 60}   quiet for an hour
//	{"action": "off"}                  quiet until turned back on
//	{"action": "on"}                   speak up again
func (s *Server) handleNotify(w http.ResponseWriter, r *http.Request) {
	if !s.authed(w, r) {
		return
	}
	now := time.Now()
	respond := func(state notify.State) {
		out := map[string]any{"ok": true, "enabled": state.Active(now)}
		if !state.Active(now) && !state.Until.IsZero() {
			out["until"] = state.Until.Format(time.RFC3339)
			out["minutes_left"] = int(state.Until.Sub(now).Minutes()) + 1
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}

	if r.Method != http.MethodPost {
		respond(notify.Load())
		return
	}
	var body struct {
		Action  string `json:"action"`
		Minutes int    `json:"minutes"`
	}
	if json.NewDecoder(r.Body).Decode(&body) != nil {
		http.Error(w, "invalid body", http.StatusBadRequest)
		return
	}
	var state notify.State
	switch body.Action {
	case "on":
		state = notify.State{Enabled: true}
	case "off":
		if body.Minutes > 0 {
			state = notify.State{Until: now.Add(time.Duration(body.Minutes) * time.Minute)}
		}
	default:
		http.Error(w, `action must be "on" or "off"`, http.StatusBadRequest)
		return
	}
	if err := notify.Save(state); err != nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "reason": err.Error()})
		return
	}
	respond(state)
}
