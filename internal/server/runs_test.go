package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func postJSON(t *testing.T, url string, body any, out any) int {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		_ = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

type sessionsBody struct {
	Sessions []sessionDTO `json:"sessions"`
}

// An agent with no terminal recipe starts as a daemon run, and is then visible,
// readable and reportable through the same endpoints a terminal session uses.
func TestAnAgentWithoutATerminalRecipeRunsHeadless(t *testing.T) {
	ts, _ := newTestServer(t, "echo working; echo all-done")
	dir := t.TempDir()

	var out map[string]any
	code := postJSON(t, ts.URL+"/api/launch", map[string]any{"project": dir, "agent": "fast", "task": "do it"}, &out)
	if code != http.StatusOK || out["ok"] != true || out["headless"] != true {
		t.Fatalf("launch = %d %v", code, out)
	}
	id, _ := out["session"].(string)
	if id == "" {
		t.Fatalf("no session id in %v", out)
	}

	var found sessionDTO
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var body sessionsBody
		resp, err := http.Get(ts.URL + "/api/sessions")
		if err != nil {
			t.Fatal(err)
		}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		for _, s := range body.Sessions {
			if s.ID == id {
				found = s
			}
		}
		if found.State == "finished" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if found.State != "finished" || found.Agent != "fast" {
		t.Fatalf("run as a session: %+v", found)
	}

	var evs struct {
		Events []struct{ Type, Text string } `json:"events"`
	}
	resp, err := http.Get(ts.URL + "/api/sessions?session=" + id)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.NewDecoder(resp.Body).Decode(&evs)
	resp.Body.Close()
	if len(evs.Events) == 0 || evs.Events[len(evs.Events)-1].Type != "Stop" {
		t.Fatalf("run history = %+v, want it to end with Stop", evs.Events)
	}
}

// With nowhere to wait for instructions, a headless run without a task would
// exit having done nothing; refuse it instead.
func TestAHeadlessRunNeedsATask(t *testing.T) {
	ts, _ := newTestServer(t, "true")
	var out map[string]any
	code := postJSON(t, ts.URL+"/api/launch", map[string]any{"project": t.TempDir(), "agent": "fast"}, &out)
	if code != http.StatusBadRequest || !strings.Contains(out["reason"].(string), "needs a task") {
		t.Fatalf("launch = %d %v", code, out)
	}
}

// An unknown agent is refused with the list of what can actually be run, so
// the chat assistant can correct itself instead of guessing again.
func TestAnUnknownAgentNamesTheOnesThatExist(t *testing.T) {
	ts, _ := newTestServer(t, "true")
	var out map[string]any
	code := postJSON(t, ts.URL+"/api/launch", map[string]any{"project": t.TempDir(), "agent": "nope", "task": "x"}, &out)
	reason, _ := out["reason"].(string)
	if code != http.StatusBadRequest || !strings.Contains(reason, "fast") || !strings.Contains(reason, "claude") {
		t.Fatalf("launch = %d %q", code, reason)
	}
}

// A follow-up to a run whose agent cannot resume must be refused with a reason,
// not reported as queued — nothing would ever pick it up.
func TestAFollowUpToARunThatCannotResumeIsRefused(t *testing.T) {
	ts, _ := newTestServer(t, "true")
	var out map[string]any
	postJSON(t, ts.URL+"/api/launch", map[string]any{"project": t.TempDir(), "agent": "fast", "task": "x"}, &out)
	id, _ := out["session"].(string)

	var reply map[string]any
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		postJSON(t, ts.URL+"/api/reply", map[string]any{"session": id, "text": "and then?"}, &reply)
		if r, _ := reply["reason"].(string); !strings.Contains(r, "still working") {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if reply["delivered"] != false || !strings.Contains(reply["reason"].(string), "cannot continue") {
		t.Fatalf("reply = %v", reply)
	}
}
