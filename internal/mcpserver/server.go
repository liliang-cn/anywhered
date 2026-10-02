// Package mcpserver exposes anywhered's agent sessions as MCP tools, so a chat
// assistant (OpenClaw's agent, Claude Desktop, ...) can answer "what's running?"
// and "tell roma to continue" in plain language.
//
// This is the inbound half of the chat integration. The outbound half — pushing
// a notice when a turn ends — stays in the relay, because an MCP server cannot
// speak first. Splitting it this way removes the guesswork the relay needed for
// inbound messages: the assistant decides what you meant, and exactly one thing
// replies to you.
package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Service answers MCP tool calls by querying the running daemon.
//
// A chat assistant spawns `anywhered mcp` as its own process, so the live
// session state is reached over the daemon's loopback API rather than shared
// in memory.
type Service struct {
	base   string // daemon base URL, e.g. http://127.0.0.1:47823
	token  string // pairing token, required on every endpoint
	client *http.Client
}

// New builds a service that talks to the daemon at base with the given token.
func New(base, token string) *Service {
	return &Service{
		base:   strings.TrimRight(base, "/"),
		token:  token,
		client: &http.Client{Timeout: 15 * time.Second},
	}
}

// sessionArg is shared by the tools that address one agent. An empty value
// means the most recently active session, which is what phrases like "tell it
// to continue" refer to.
type sessionArg struct {
	Session string `json:"session,omitempty" jsonschema:"Which agent: a project name (e.g. \"roma\") or a session id from list_sessions. Omit to mean the most recently active one."`
}

type listInput struct{}

type sendInput struct {
	sessionArg
	Text string `json:"text" jsonschema:"The instruction, in the user's own words."`
}

type outputInput struct {
	sessionArg
	Limit int `json:"limit,omitempty" jsonschema:"How many recent events to include (default 5, max 20)."`
}

// Server builds an MCP server exposing the session tools. Descriptions are
// written for the model: they say when to reach for each tool, since that
// judgement is what replaces guessing at the user's intent.
func (s *Service) Server() *mcp.Server {
	// The instructions exist because "anywhered" means nothing to a model, and
	// because a person does not say "coding agent" — they say "claude code", or
	// the name of the project. Naming the actual things closes that gap: without
	// it, "claude code 卡了吗" has to be translated into "coding agents" before any
	// of these tools look relevant.
	srv := mcp.NewServer(&mcp.Implementation{Name: "anywhered", Version: "1"}, &mcp.ServerOptions{
		Instructions: "These tools control the coding agents running in terminal tabs on the " +
			"user's own Mac — Claude Code (`claude`), Codex, Gemini CLI. The user calls them by " +
			"product name (\"claude code\", \"cc\") or by project directory (\"edumind\", \"roma\", " +
			"\"qilang\"); both mean an agent these tools can see. Use them whenever the user asks " +
			"what is running, tells one of them to do something, wants a new one started, or asks " +
			"for quiet. They are not about this chat assistant, and not about anything in the cloud.",
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "list_sessions",
		Description: "List the coding agents on the user's machine — Claude Code / Codex / Gemini in " +
			"terminal tabs, and headless runs of any agent — project, agent, state (working / waiting_for_you / " +
			"finished / failed / gone), when each was last active, and what " +
			"it last said. Use this whenever the user asks what is running, what the status is, " +
			"or which one needs attention. state=gone means its terminal was closed and it can " +
			"no longer be reached; do not offer to send it anything.",
	}, s.listSessions)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "send_to_session",
		Description: "Send an instruction to a Claude Code (or Codex/Gemini) agent — continue, " +
			"answer its question, or give it new work. Use this whenever the user is directing an agent rather " +
			"than chatting with you. Report back exactly what this tool returns: it says " +
			"whether the agent received the instruction, is merely queued to see it later, " +
			"or is no longer running. Never tell the user an agent started working unless " +
			"the result says it was delivered.",
	}, s.sendToSession)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "start_agent",
		Description: "Start a coding agent in a project. Claude Code, Codex and Gemini open in a NEW " +
			"terminal tab; any other installed agent (kimi, opencode, hermes, pi, copilot, goose) runs " +
			"headless and posts its reply back here when done. Use this when the user wants work " +
			"started where nothing is running yet — \"开一个 edumind 把错误类型重构了\". If an agent " +
			"is already running for that project, prefer send_to_session: starting a second one " +
			"in the same checkout means two agents editing the same files.",
	}, s.startAgent)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "set_notifications",
		Description: "Turn the Claude Code / Codex agents' notifications to this chat on or off, " +
			"or ask whether they are on. Use this when the user wants quiet — \"别吵我\", \"安静一小时\", \"先别发通知了\" — " +
			"and again when they want them back. Muting drops notices rather than saving them " +
			"up, so nothing is delivered in a burst afterwards; the agents keep working either " +
			"way, and everything is still visible in the app.",
	}, s.setNotifications)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "get_session_output",
		Description: "Read what one Claude Code / Codex agent recently did and said. Use this to " +
			"answer \"what is it working on\", \"what did it say\", or \"why is it stuck\" without the user " +
			"having to go back to the terminal.",
	}, s.sessionOutput)

	return srv
}

// Run serves the tools over stdio until the client disconnects.
func (s *Service) Run(ctx context.Context) error {
	return s.Server().Run(ctx, &mcp.StdioTransport{})
}

func (s *Service) listSessions(_ context.Context, _ *mcp.CallToolRequest, _ listInput) (*mcp.CallToolResult, any, error) {
	list := s.sessions()
	if len(list) == 0 {
		return text("No agent sessions are being tracked right now."), nil, nil
	}
	var b strings.Builder
	b.WriteString("Active agent sessions (newest first):\n")
	for _, x := range list {
		fmt.Fprintf(&b, "- project=%s state=%s last_activity=%s session=%s",
			x.Project, x.State, x.When.Format(time.RFC3339), x.ID)
		if x.Agent != "" {
			// Only headless runs carry it; a terminal session's agent is
			// whatever is in the tab.
			fmt.Fprintf(&b, " agent=%s headless", x.Agent)
		}
		b.WriteString("\n")
		if x.Summary != "" {
			fmt.Fprintf(&b, "  latest: %s\n", truncate(x.Summary, 200))
		}
	}
	return text(strings.TrimRight(b.String(), "\n")), nil, nil
}

func (s *Service) sendToSession(_ context.Context, _ *mcp.CallToolRequest, in sendInput) (*mcp.CallToolResult, any, error) {
	body := strings.TrimSpace(in.Text)
	if body == "" {
		return errorText("text is required"), nil, nil
	}
	target, ok := s.resolve(in.Session)
	if !ok {
		return errorText(fmt.Sprintf("no session matches %q — call list_sessions first", in.Session)), nil, nil
	}
	if target.State == "gone" {
		return errorText(fmt.Sprintf("%s is not running any more, so nothing received this. "+
			"Tell the user it was NOT delivered; they need to reopen that agent.", target.Project)), nil, nil
	}
	res, err := s.postReply(target.ID, body)
	if err != nil {
		return errorText(err.Error()), nil, nil
	}
	switch {
	case !res.Delivered:
		// The daemon proved the agent is unreachable. Say so plainly: a person who
		// is told their instruction is "queued" hears "it started".
		return errorText(fmt.Sprintf("NOT delivered to %s: %s. Nothing received this instruction — "+
			"tell the user it did not go through.", target.Project, res.Reason)), nil, nil
	case res.Immediate:
		return text(fmt.Sprintf("Delivered to %s — typed into its terminal, it is acting on it now.", target.Project)), nil, nil
	default:
		return text(fmt.Sprintf("Queued for %s — it has NOT seen this yet and will only pick it up "+
			"when its current turn ends. Say it is queued, not that it started.", target.Project)), nil, nil
	}
}

type notifyInput struct {
	Action  string `json:"action" jsonschema:"\"off\" to stop notifying this chat, \"on\" to resume, \"status\" to just ask."`
	Minutes int    `json:"minutes,omitempty" jsonschema:"With action=off, be quiet for this many minutes and then resume by itself. Omit to stay quiet until turned back on."`
}

func (s *Service) setNotifications(_ context.Context, _ *mcp.CallToolRequest, in notifyInput) (*mcp.CallToolResult, any, error) {
	action := strings.ToLower(strings.TrimSpace(in.Action))
	switch action {
	case "", "status":
		action = "status"
	case "on", "off":
	default:
		return errorText(fmt.Sprintf("action must be on, off or status (got %q)", in.Action)), nil, nil
	}
	res, err := s.postNotify(action, in.Minutes)
	if err != nil {
		return errorText(err.Error()), nil, nil
	}
	switch {
	case res.Enabled:
		return text("Notifications are ON — agents will report turns, questions and problems here."), nil, nil
	case res.MinutesLeft > 0:
		return text(fmt.Sprintf("Notifications are OFF for another %d minute(s), then they come back on "+
			"by themselves. Notices during that time are dropped, not saved up.", res.MinutesLeft)), nil, nil
	default:
		return text("Notifications are OFF until turned back on. Nothing will be sent here; the agents " +
			"carry on working and everything is still in the app."), nil, nil
	}
}

// notifyResult is the switch as the daemon reports it.
type notifyResult struct {
	Enabled     bool   `json:"enabled"`
	Until       string `json:"until"`
	MinutesLeft int    `json:"minutes_left"`
}

// postNotify reads the switch with GET and changes it with POST.
func (s *Service) postNotify(action string, minutes int) (notifyResult, error) {
	var out notifyResult
	if action == "status" {
		return out, s.get("/api/notify", nil, &out)
	}
	payload, _ := json.Marshal(map[string]any{"action": action, "minutes": minutes})
	err := s.do(http.MethodPost, "/api/notify", nil, bytes.NewReader(payload), &out)
	return out, err
}

type startInput struct {
	Project  string `json:"project" jsonschema:"Which project to work in: a name the machine has seen an agent run in (e.g. \"edumind\"), or an absolute path."`
	Task     string `json:"task,omitempty" jsonschema:"What to do first, in the user's own words. Omit to just open the agent and leave it waiting."`
	Agent    string `json:"agent,omitempty" jsonschema:"Which CLI to start. claude (default), codex and gemini open in a terminal tab. Any other installed agent — kimi, opencode, hermes, pi, copilot, goose — runs headless: no tab, a task is required, and its reply comes back to this chat when it finishes."`
	Headless bool   `json:"headless,omitempty" jsonschema:"Run without a terminal tab even for claude or codex: the reply comes back to this chat instead of sitting in a tab. Requires a task."`
	Continue bool   `json:"continue,omitempty" jsonschema:"Resume the last session in that directory instead of starting cold. Use when the user says continue/接着做, or when restarting an agent that died."`
}

func (s *Service) startAgent(_ context.Context, _ *mcp.CallToolRequest, in startInput) (*mcp.CallToolResult, any, error) {
	if strings.TrimSpace(in.Project) == "" {
		return errorText("project is required — say which repo to work in"), nil, nil
	}
	// Warn rather than refuse: two agents in one checkout is usually a mistake,
	// but the user may well have meant it.
	var already string
	if x, ok := s.resolve(in.Project); ok && x.State != "gone" {
		already = fmt.Sprintf(" Note: %s already has an agent running (state=%s) — if the user "+
			"meant that one, use send_to_session instead.", x.Project, x.State)
	}
	res, err := s.postLaunch(in)
	if err != nil {
		return errorText(err.Error()), nil, nil
	}
	if !res.OK {
		return errorText("Could not start it: " + res.Reason), nil, nil
	}
	if res.Headless {
		// No tab to wait for: the daemon owns the run, so its id is known now
		// and its reply will arrive here on its own.
		return text(fmt.Sprintf("Started %s headless in %s (%s) as session %s. It has no terminal; "+
			"its reply will be posted to this chat when it finishes, and it shows in list_sessions now. "+
			"Follow-ups go through send_to_session once it has finished.%s",
			res.Agent, res.Project, res.Cwd, res.Session, already)), nil, nil
	}
	msg := fmt.Sprintf("Started %s in %s (%s).", res.Agent, res.Project, res.Cwd)
	if strings.TrimSpace(in.Task) != "" {
		msg += " The task was handed to it as its first instruction."
	} else {
		msg += " It is open and waiting for an instruction."
	}
	// The session id is assigned by the agent itself and only reaches this daemon
	// with its first hook, so it cannot be reported yet.
	msg += " It will appear in list_sessions once it reports in (a few seconds)." + already
	return text(msg), nil, nil
}

// launchResult is what the daemon says came of opening a tab.
type launchResult struct {
	OK       bool   `json:"ok"`
	Headless bool   `json:"headless"`
	Session  string `json:"session"`
	Reason   string `json:"reason"`
	Cwd      string `json:"cwd"`
	Project  string `json:"project"`
	Agent    string `json:"agent"`
	Tty      string `json:"tty"`
}

func (s *Service) postLaunch(in startInput) (launchResult, error) {
	payload, _ := json.Marshal(map[string]any{
		"project": in.Project, "task": in.Task, "agent": in.Agent, "continue": in.Continue,
		"headless": in.Headless,
	})
	var out launchResult
	err := s.do(http.MethodPost, "/api/launch", nil, bytes.NewReader(payload), &out)
	return out, err
}

func (s *Service) sessionOutput(_ context.Context, _ *mcp.CallToolRequest, in outputInput) (*mcp.CallToolResult, any, error) {
	target, ok := s.resolve(in.Session)
	if !ok {
		return errorText(fmt.Sprintf("no session matches %q — call list_sessions first", in.Session)), nil, nil
	}
	limit := in.Limit
	if limit <= 0 || limit > 20 {
		limit = 5
	}
	events, err := s.fetchEvents(target.ID)
	if err != nil {
		return errorText(err.Error()), nil, nil
	}
	if len(events) == 0 {
		return text(fmt.Sprintf("No recorded output for %s yet.", target.Project)), nil, nil
	}
	if len(events) > limit {
		events = events[len(events)-limit:]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Recent activity for %s:\n", target.Project)
	for _, ev := range events {
		line := ev.Text
		if line == "" {
			line = ev.Summary
		}
		fmt.Fprintf(&b, "- [%s] %s: %s\n", ev.OccurredAt.Format("15:04:05"), ev.Type, truncate(line, 400))
	}
	return text(strings.TrimRight(b.String(), "\n")), nil, nil
}

// sessionInfo is one agent session, collapsed from its events.
type sessionInfo struct {
	ID      string    `json:"id"`
	Agent   string    `json:"agent"`
	Project string    `json:"project"`
	State   string    `json:"state"`
	Summary string    `json:"summary"`
	When    time.Time `json:"last_activity"`
	Waiting bool      `json:"waiting"`
}

// sessions asks the daemon for its session list (already newest-first).
func (s *Service) sessions() []sessionInfo {
	var body struct {
		Sessions []sessionInfo `json:"sessions"`
	}
	if err := s.get("/api/sessions", nil, &body); err != nil {
		return nil
	}
	return body.Sessions
}

// event is one recorded agent event, as the daemon reports it.
type event struct {
	Type       string    `json:"type"`
	Summary    string    `json:"summary"`
	Text       string    `json:"text"`
	OccurredAt time.Time `json:"occurred_at"`
}

func (s *Service) fetchEvents(sessionID string) ([]event, error) {
	var body struct {
		Events []event `json:"events"`
	}
	err := s.get("/api/sessions", url.Values{"session": {sessionID}}, &body)
	return body.Events, err
}

// replyResult is what the daemon says became of an instruction: whether it
// reached the agent at all, and whether the agent has already seen it.
type replyResult struct {
	Delivered bool   `json:"delivered"`
	Immediate bool   `json:"immediate"`
	Reason    string `json:"reason"`
}

func (s *Service) postReply(sessionID, text string) (replyResult, error) {
	payload, _ := json.Marshal(map[string]string{"session": sessionID, "text": text})
	var out replyResult
	err := s.do(http.MethodPost, "/api/reply", nil, bytes.NewReader(payload), &out)
	return out, err
}

func (s *Service) get(path string, q url.Values, out any) error {
	return s.do(http.MethodGet, path, q, nil, out)
}

// do calls the daemon, adding the pairing token every endpoint requires.
func (s *Service) do(method, path string, q url.Values, body *bytes.Reader, out any) error {
	if q == nil {
		q = url.Values{}
	}
	q.Set("token", s.token)
	var reader interface{ Read([]byte) (int, error) }
	if body != nil {
		reader = body
	}
	req, err := http.NewRequest(method, s.base+path+"?"+q.Encode(), reader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("anywhered daemon unreachable at %s (is it running?): %w", s.base, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("anywhered daemon returned %s for %s", resp.Status, path)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// resolve accepts a session id or a project name (exact, then prefix,
// case-insensitive). An empty selector means the most recently active session.
func (s *Service) resolve(selector string) (sessionInfo, bool) {
	list := s.sessions()
	if len(list) == 0 {
		return sessionInfo{}, false
	}
	selector = strings.TrimSpace(selector)
	if selector == "" {
		// "tell it to continue" means the agent still there to hear it, not a
		// closed tab that happens to have the newest event.
		if x, ok := firstLive(list); ok {
			return x, true
		}
		return list[0], true
	}
	lower := strings.ToLower(selector)
	exact := func(x sessionInfo) bool { return x.ID == selector || strings.EqualFold(x.Project, selector) }
	prefix := func(x sessionInfo) bool { return strings.HasPrefix(strings.ToLower(x.Project), lower) }
	// A project name can match both a closed tab and the one reopened in its
	// place; the live one is what the user means.
	for _, match := range []func(sessionInfo) bool{exact, prefix} {
		var fallback sessionInfo
		found := false
		for _, x := range list {
			if !match(x) {
				continue
			}
			if x.State != "gone" {
				return x, true
			}
			if !found {
				fallback, found = x, true
			}
		}
		if found {
			return fallback, true
		}
	}
	return sessionInfo{}, false
}

// firstLive returns the most recently active session that can still be reached.
func firstLive(list []sessionInfo) (sessionInfo, bool) {
	for _, x := range list {
		if x.State != "gone" {
			return x, true
		}
	}
	return sessionInfo{}, false
}

func text(body string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: body}}}
}

// errorText reports a tool-level failure, which the model can recover from by
// calling list_sessions rather than giving up.
func errorText(body string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: body}},
	}
}

func truncate(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
