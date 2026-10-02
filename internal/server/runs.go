package server

import (
	"fmt"
	"sort"
	"strings"

	"github.com/liliang-cn/anywhered/internal/events"
	"github.com/liliang-cn/anywhered/internal/inbox"
	"github.com/liliang-cn/anywhered/internal/orchestrator"
)

// The chat assistant reaches agents through one vocabulary — sessions it can
// list, read, and send to — whether the agent sits in a terminal tab and
// reports through hooks, or was started headlessly by this daemon and reports
// through the orchestrator. This file is the second half: it presents the
// daemon's own runs in the shape the first half already uses.

// headlessNames maps what a person calls an agent to the provider that runs it
// without a terminal. Only the ones whose names differ need an entry.
var headlessNames = map[string]string{
	"claude": "claude-code",
	"gemini": "gemini-cli",
	"cursor": "cursor-agent",
}

// headlessProvider resolves a spoken agent name to a provider name.
func headlessProvider(want string) string {
	if p, ok := headlessNames[want]; ok {
		return p
	}
	return want
}

// runSessions lists the daemon's runs as sessions.
func (s *Server) runSessions() []sessionDTO {
	if s.mgr == nil {
		return nil
	}
	infos := s.mgr.List()
	out := make([]sessionDTO, 0, len(infos))
	for _, info := range infos {
		dto := sessionDTO{
			ID:      info.ID,
			Agent:   info.Provider,
			Project: projectOf(info.Cwd),
			State:   runState(info.State),
			Summary: info.Prompt,
			When:    info.UpdatedAt,
		}
		if dto.Project == "" {
			dto.Project = info.Provider
		}
		if run, ok := s.mgr.Get(info.ID); ok {
			if reply := lastReply(run.EventsSince(0)); reply != "" {
				dto.Text = reply
			}
		}
		out = append(out, dto)
	}
	return out
}

// runState maps a run state onto the session states the chat side knows.
func runState(state string) string {
	switch state {
	case orchestrator.StateRunning:
		return "working"
	case orchestrator.StateFailed:
		return "failed"
	default:
		return "finished"
	}
}

// lastReply is the most recent thing the agent said in a run.
func lastReply(evs []events.Event) string {
	for i := len(evs) - 1; i >= 0; i-- {
		ev := evs[i]
		switch ev.Type {
		case events.TypeRunCompleted, events.TypeRunFailed:
			if t := payloadText(ev.Payload, "summary"); t != "" {
				return t
			}
		case events.TypeAgentMessage:
			if role, _ := ev.Payload["role"].(string); role == "assistant" {
				if delta, _ := ev.Payload["delta"].(bool); delta {
					continue // a fragment; the whole message follows it
				}
				if t := payloadText(ev.Payload, "text"); t != "" {
					return t
				}
			}
		}
	}
	return ""
}

// runEvents renders a run's history in the session-event shape, keeping what a
// person would want read back to them and dropping the token-level stream.
func runEvents(evs []events.Event) []inbox.Event {
	out := make([]inbox.Event, 0, len(evs))
	for _, ev := range evs {
		e := inbox.Event{OccurredAt: ev.OccurredAt}
		switch ev.Type {
		case events.TypeUserPrompt:
			e.Type, e.Text = "UserPromptSubmit", payloadText(ev.Payload, "text")
		case events.TypeAgentMessage:
			role, _ := ev.Payload["role"].(string)
			delta, _ := ev.Payload["delta"].(bool)
			if role != "assistant" || delta {
				continue
			}
			e.Type, e.Text = "AssistantMessage", payloadText(ev.Payload, "text")
		case events.TypeAgentToolCall:
			e.Type, e.Summary = "PreToolUse", toolName(ev.Payload)
		case events.TypeRunCompleted:
			e.Type, e.Text = "Stop", payloadText(ev.Payload, "summary")
		case events.TypeRunFailed:
			e.Type = "StopFailure"
			if e.Text = payloadText(ev.Payload, "summary"); e.Text == "" {
				e.Text = payloadText(ev.Payload, "error")
			}
		default:
			continue
		}
		if e.Text == "" && e.Summary == "" {
			continue
		}
		out = append(out, e)
	}
	return out
}

func payloadText(p map[string]any, key string) string {
	v, _ := p[key].(string)
	return strings.TrimSpace(v)
}

// toolName finds a tool call's name across the shapes providers emit it in.
func toolName(p map[string]any) string {
	for _, k := range []string{"name", "tool", "type"} {
		if v := payloadText(p, k); v != "" {
			return v
		}
	}
	return "tool"
}

// startHeadless starts a run for a chat request, with no terminal.
//
// A task is required. A terminal agent with no task sits at its prompt waiting
// for one; a headless run has nowhere to wait and would exit having done
// nothing.
func (s *Server) startHeadless(want, dir, task string, resume bool) (map[string]any, error) {
	prov := headlessProvider(want)
	if s.mgr == nil || !s.mgr.HasProvider(prov) {
		return nil, fmt.Errorf("unknown agent %q — this machine can run: %s", want, s.agentList())
	}
	if strings.TrimSpace(task) == "" {
		return nil, fmt.Errorf("%s runs without a terminal, so it needs a task to start with", prov)
	}
	var (
		run *orchestrator.Run
		err error
	)
	if resume {
		run, err = s.mgr.Continue(prov, task, dir)
	} else {
		run, err = s.mgr.Create(prov, task, dir)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "headless": true, "session": run.ID, "agent": prov, "cwd": dir}, nil
}

// agentList names every agent a chat request may start: the terminal ones, and
// whatever the daemon can run headless.
func (s *Server) agentList() string {
	seen := map[string]bool{}
	var names []string
	for name := range agents {
		if name != "claude-code" {
			seen[name] = true
			names = append(names, name)
		}
	}
	if s.mgr != nil {
		for _, p := range s.mgr.Providers() {
			if p == "echo" {
				continue
			}
			short := p
			for spoken, prov := range headlessNames {
				if prov == p {
					short = spoken
				}
			}
			if !seen[short] {
				seen[short] = true
				names = append(names, short)
			}
		}
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// deliverToRun sends a follow-up into a run the daemon started.
func (s *Server) deliverToRun(run *orchestrator.Run, text string) delivery {
	if run.State() == orchestrator.StateRunning {
		return delivery{Via: "none", Reason: "it is still working on its last instruction; " +
			"send this once it reports back"}
	}
	if run.SessionID() == "" {
		return delivery{Via: "none", Reason: run.Provider + " cannot continue a conversation — " +
			"start a new run with this as its task instead"}
	}
	if _, err := s.mgr.FollowUp(run.ID, text); err != nil {
		return delivery{Via: "none", Reason: err.Error()}
	}
	return delivery{Delivered: true, Immediate: true, Via: "run"}
}
