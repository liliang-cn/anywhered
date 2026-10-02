package openclaw

import (
	"strings"

	"github.com/liliang-cn/anywhered/internal/inbox"
)

// Run lifecycle event types, as the orchestrator names them. Spelled out here
// rather than imported so this package does not depend on the orchestrator.
const (
	runStarted   = "run.started"
	runCompleted = "run.completed"
	runFailed    = "run.failed"
	humanInput   = "human_input_required"
)

// FromRun turns one moment of a daemon-started run into the event the relay
// announces, reusing the hook vocabulary so a headless kimi run reads in chat
// exactly like a Claude Code session in a terminal.
//
// The session id is the run id, so the chat assistant can address the run
// with the same tools it uses for terminal sessions.
func FromRun(runID, agent, cwd, prompt, typ string, payload map[string]any) (inbox.Event, bool) {
	ev := inbox.Event{Agent: agent, SessionID: runID, Cwd: cwd}
	text := func(key string) string {
		v, _ := payload[key].(string)
		return strings.TrimSpace(v)
	}
	switch typ {
	case runStarted:
		ev.Type, ev.Summary = "SessionStart", prompt
	case runCompleted:
		ev.Type, ev.Text = "Stop", text("summary")
	case runFailed:
		// The summary is the CLI's own account when there is one; the error is
		// what went wrong before the CLI could say anything.
		ev.Type = "StopFailure"
		if ev.Text = text("summary"); ev.Text == "" {
			ev.Text = text("error")
		}
	case humanInput:
		ev.Type, ev.Summary = "human_input_required", text("summary")
	default:
		return inbox.Event{}, false
	}
	return ev, true
}
