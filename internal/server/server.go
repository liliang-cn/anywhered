// Package server is anywhere's local bridge: it exposes the orchestrator over
// WebSocket channels bound to loopback. Access control and encryption are
// delegated to SSH: the phone reaches this daemon through an SSH port-forward
// (ssh -L) to 127.0.0.1, so there is no in-daemon auth/TLS — SSH keys gate who
// can open the tunnel. New code (not in roma/Agent): WebSocket control/event/
// terminal streaming over the structured protocol.
package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/liliang-cn/anywhered/internal/checkpoints"
	"github.com/liliang-cn/anywhered/internal/files"
	"github.com/liliang-cn/anywhered/internal/inbox"
	"github.com/liliang-cn/anywhered/internal/iterm"
	"github.com/liliang-cn/anywhered/internal/orchestrator"
	"github.com/liliang-cn/anywhered/internal/push"
	"github.com/liliang-cn/anywhered/internal/reach"
	"github.com/liliang-cn/anywhered/internal/replies"
	"github.com/liliang-cn/anywhered/internal/termsession"
	"github.com/liliang-cn/anywhered/internal/tmux"
	"github.com/liliang-cn/anywhered/internal/usage"
)

type Server struct {
	mgr     *orchestrator.Manager
	cps     *checkpoints.Registry
	term    *termsession.Manager
	pusher  *push.Sender   // optional; device-token registration
	inbox   *inbox.Inbox   // unified cross-agent event feed
	replies *replies.Queue // answers waiting to be injected via the Stop hook
	token   string         // pairing secret; required as ?token= on every endpoint
	// The MCP-over-HTTP transport, built on first use (see mcphttp.go).
	mcpOnce sync.Once
	mcp     http.Handler
	port    string // the port actually listened on, for the loopback self-call
}

func New(mgr *orchestrator.Manager, cps *checkpoints.Registry, term *termsession.Manager, pusher *push.Sender, ib *inbox.Inbox, rq *replies.Queue, token string) *Server {
	if rq == nil {
		rq = replies.New()
	}
	return &Server{mgr: mgr, cps: cps, term: term, pusher: pusher, inbox: ib, replies: rq, token: token}
}

// authed reports whether the request carries the correct pairing token. On
// failure it writes 401 and returns false.
func (s *Server) authed(w http.ResponseWriter, r *http.Request) bool {
	if s.token == "" || r.URL.Query().Get("token") == s.token {
		return true
	}
	http.Error(w, "unauthorized", http.StatusUnauthorized)
	return false
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/control", s.handleControl)
	mux.HandleFunc("/terminal", s.handleTerminal) // agent-run output (read-only)
	mux.HandleFunc("/termdata", s.handleTermData) // terminal session (bidirectional)
	mux.HandleFunc("/hook", s.handleHook)         // agent hook ingest -> inbox
	// Session query/command API. `anywhered mcp` is spawned as its own process
	// by a chat assistant, so it reaches the daemon's live state through here
	// rather than sharing memory.
	mux.HandleFunc("/api/sessions", s.handleSessions)
	mux.HandleFunc("/api/reply", s.handleReply)
	mux.HandleFunc("/api/launch", s.handleLaunch)
	mux.HandleFunc("/api/notify", s.handleNotify)
	// The same tools `anywhered mcp` serves over stdio, for a chat assistant
	// that runs on another machine.
	mux.HandleFunc(mcpPath, s.handleMCP)
	return mux
}

// sessionDTO is one agent session as reported to API clients.
type sessionDTO struct {
	ID      string    `json:"id"`
	Agent   string    `json:"agent,omitempty"`
	Project string    `json:"project"`
	State   string    `json:"state"`
	Summary string    `json:"summary,omitempty"`
	Text    string    `json:"text,omitempty"`
	When    time.Time `json:"last_activity"`
	Waiting bool      `json:"waiting"`
}

// handleSessions lists recent agent sessions, or one session's events when
// ?session= is given.
func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	if !s.authed(w, r) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if id := r.URL.Query().Get("session"); id != "" {
		if s.mgr != nil {
			if run, ok := s.mgr.Get(id); ok {
				_ = json.NewEncoder(w).Encode(map[string]any{"events": runEvents(run.EventsSince(0))})
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"events": s.inbox.EventsForSession(id)})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"sessions": s.sessionList()})
}

// sessionList collapses the inbox into one entry per session, newest first.
func (s *Server) sessionList() []sessionDTO {
	events := s.inbox.Recent(recentWindow)
	byID := map[string]*sessionDTO{}
	for _, ev := range events {
		if ev.SessionID == "" {
			continue
		}
		cur, ok := byID[ev.SessionID]
		if !ok {
			cur = &sessionDTO{ID: ev.SessionID}
			byID[ev.SessionID] = cur
		}
		if ev.OccurredAt.After(cur.When) {
			cur.When = ev.OccurredAt
			cur.State = sessionState(ev.Type)
			cur.Summary = ev.Summary
			cur.Text = ev.Text
			if p := projectOf(ev.Cwd); p != "" {
				cur.Project = p
			}
		}
	}
	out := make([]sessionDTO, 0, len(byID))
	live := reach.AgentTTYs()
	for _, v := range byID {
		v.Waiting = s.replies.Waiting(v.ID)
		// An agent whose tab is closed still has a last event and would otherwise
		// read as merely "finished" — the state that invites someone to send it
		// more work.
		if reach.For(events, live, v.ID).Gone {
			v.State, v.Waiting = "gone", false
		}
		out = append(out, *v)
	}
	out = append(out, s.runSessions()...)
	sort.Slice(out, func(i, j int) bool { return out[i].When.After(out[j].When) })
	return out
}

// handleReply queues an instruction for a terminal-run agent; its Stop hook
// picks it up when the current turn ends.
func (s *Server) handleReply(w http.ResponseWriter, r *http.Request) {
	if !s.authed(w, r) {
		return
	}
	var body struct {
		Session string `json:"session"`
		Text    string `json:"text"`
	}
	if json.NewDecoder(r.Body).Decode(&body) != nil || body.Session == "" || body.Text == "" {
		http.Error(w, "session and text are required", http.StatusBadRequest)
		return
	}
	out := s.deliver(r.Context(), body.Session, body.Text)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok": out.Delivered, "delivered": out.Delivered,
		"immediate": out.Immediate, "via": out.Via, "reason": out.Reason,
	})
}

// delivery is what became of an instruction meant for a terminal-run agent.
type delivery struct {
	Delivered bool   // it reached the agent, or is queued somewhere that will
	Immediate bool   // the agent has it now, rather than at its next turn end
	Via       string // tmux | terminal | queued | none
	Reason    string // why nothing was delivered, in words for the person who asked
}

// deliver sends an instruction to a terminal-run agent by whichever route can
// actually reach it.
//
// Every caller goes through here — the chat assistant over /api/reply and the
// app over local_send — because the routes are not interchangeable and the
// difference matters to whoever is waiting for an answer. Ordered by how well
// each one works:
//
//  1. tmux — type into the pane.
//  2. terminal — type into the iTerm2 tab. Reaches the agent whatever it is
//     doing: idle, mid-prompt, or stuck at a permission dialog.
//  3. queued — park it for the Stop hook, which applies it when the current
//     turn ends. Only useful for an agent that is going to end a turn.
//  4. none — refused. An agent whose tab is closed will never drain a queue,
//     and telling someone their instruction is "queued" reads as "it started".
func (s *Server) deliver(ctx context.Context, sessionID, text string) delivery {
	if s.mgr != nil {
		if run, ok := s.mgr.Get(sessionID); ok {
			return s.deliverToRun(run, text)
		}
	}
	if pane := s.inbox.PaneForSession(sessionID); pane != "" {
		_ = tmux.SendText(pane, text)
		_ = tmux.SendKey(pane, "Enter")
		return delivery{Delivered: true, Immediate: true, Via: "tmux"}
	}
	at := reach.For(s.inbox.Recent(recentWindow), reach.AgentTTYs(), sessionID)
	switch {
	case at.Gone:
		return delivery{Via: "none", Reason: at.Reason}
	case at.TTY != "" && s.typeIntoTerminal(ctx, at.TTY, text):
		return delivery{Delivered: true, Immediate: true, Via: "terminal"}
	}
	s.replies.Push(sessionID, text)
	return delivery{Delivered: true, Immediate: s.replies.Waiting(sessionID), Via: "queued"}
}

// recentWindow is how far back delivery looks for terminal ownership. It has to
// cover every session still worth addressing, not just the busy ones: a session
// whose last report has aged out looks like it never reported a terminal, and
// then an instruction for it is queued instead of refused.
const recentWindow = 2000

// typeIntoTerminal types text into a terminal tab, reporting whether it landed.
// Only iTerm2 is supported: it is scriptable per tab and can be addressed by
// tty, which Terminal.app cannot.
func (s *Server) typeIntoTerminal(ctx context.Context, tty, text string) bool {
	if tty == "" {
		return false
	}
	if err := iterm.SendText(ctx, tty, text); err != nil {
		log.Printf("anywhered: could not type into %s: %v", tty, err)
		return false
	}
	return true
}

func sessionState(eventType string) string {
	switch eventType {
	case "Stop", "SubagentStop":
		return "finished"
	case "Notification", "human_input_required":
		return "waiting_for_you"
	default:
		return "working"
	}
}

func projectOf(cwd string) string {
	cwd = strings.TrimRight(cwd, "/")
	if i := strings.LastIndex(cwd, "/"); i >= 0 {
		return cwd[i+1:]
	}
	return cwd
}

// handleHook ingests a Claude Code-style hook event (POSTed by `anywhered
// hook`) into the unified inbox, and pushes a notification for the events that
// warrant attention.
func (s *Server) handleHook(w http.ResponseWriter, r *http.Request) {
	if !s.authed(w, r) {
		return
	}
	var e inbox.Event
	if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
		http.Error(w, "bad event", http.StatusBadRequest)
		return
	}
	// Resolve the opaque tmux pane ($TMUX_PANE, e.g. "%3") to its session name so
	// the app can attach the very same tmux session — every view (Terminals tab,
	// session detail) then subscribes to one PTY rather than a parallel stream.
	if e.TmuxPane != "" && e.TmuxSession == "" {
		if name, err := tmux.SessionForPane(e.TmuxPane); err == nil {
			e.TmuxSession = name
		}
	}
	added := s.inbox.Add(e)
	if s.pusher != nil {
		switch added.Type {
		case "Notification":
			s.pusher.Notify(added.Agent+" needs you", added.Summary, map[string]string{"session": added.SessionID})
		case "Stop":
			s.pusher.Notify(added.Agent+" finished", added.Summary, map[string]string{"session": added.SessionID})
		}
	}
	// A Notification in a tmux pane usually means the agent is showing a choice
	// menu. Parse it into structured options so the app renders the same
	// approval buttons it shows for app-launched runs.
	if added.Type == "Notification" && added.TmuxPane != "" {
		go s.emitMenuChoice(added)
	}

	// The agent is blocked in its Stop hook while this request is open, which is
	// the one moment a terminal session can be answered without tmux. If the
	// hook asked us to wait, hold the response until a reply shows up (from the
	// app or a chat channel) and hand it back for injection.
	if added.SessionID != "" && (added.Type == "Stop" || added.Type == "SubagentStop") {
		// Take anything already parked (sent while the agent was busy), then
		// optionally hold the turn open for a fresh answer.
		reply := s.replies.TryTake(added.SessionID)
		if reply == "" {
			reply = s.replies.Wait(r.Context(), added.SessionID, waitParam(r))
		}
		if reply != "" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"reply": reply})
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// waitParam reads ?wait=<seconds>, capped so a stuck hook can't hang an agent
// indefinitely.
func waitParam(r *http.Request) time.Duration {
	secs, err := strconv.Atoi(r.URL.Query().Get("wait"))
	if err != nil || secs <= 0 {
		return 0
	}
	if secs > 86400 {
		secs = 86400 // a day; the hook asked to listen "forever"
	}
	return time.Duration(secs) * time.Second
}

// emitMenuChoice captures the agent's tmux pane, parses a numbered selection
// menu (retrying briefly while it renders), and adds a human_input_required
// event carrying the options.
func (s *Server) emitMenuChoice(src inbox.Event) {
	for attempt := 0; attempt < 4; attempt++ {
		time.Sleep(250 * time.Millisecond)
		text, err := tmux.CapturePane(src.TmuxPane)
		if err != nil {
			continue
		}
		mc, ok := tmux.ParseMenu(text)
		if !ok {
			continue
		}
		s.inbox.Add(inbox.Event{
			Agent:       src.Agent,
			Type:        "human_input_required",
			SessionID:   src.SessionID,
			Cwd:         src.Cwd,
			Summary:     mc.Question,
			Options:     mc.Options,
			TmuxPane:    src.TmuxPane,
			TmuxSession: src.TmuxSession,
		})
		return
	}
}

// watchSession streams a session's live status line (the agent's spinner +
// timer, e.g. "✽ Julienning… (28s · still thinking)") by polling its tmux pane
// once a second until the client unwatches or the connection closes.
func (s *Server) watchSession(ctx context.Context, cn *conn, sid string) {
	pane := s.inbox.PaneForSession(sid)
	if pane == "" {
		return
	}
	cn.watchMu.Lock()
	if cn.watches == nil {
		cn.watches = make(map[string]context.CancelFunc)
	}
	if _, ok := cn.watches[sid]; ok { // already watching
		cn.watchMu.Unlock()
		return
	}
	wctx, cancel := context.WithCancel(ctx)
	cn.watches[sid] = cancel
	cn.watchMu.Unlock()

	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		last := ""
		for {
			select {
			case <-wctx.Done():
				return
			case <-t.C:
				text, err := tmux.CapturePane(pane)
				if err != nil {
					continue
				}
				if st := tmux.StatusLine(text); st != last {
					last = st
					_ = cn.writeJSON(wctx, serverMsg{Type: "session_status", ID: sid, Status: st})
				}
			}
		}
	}()
}

// conn wraps a websocket with a write mutex so multiple goroutines (control
// replies + per-run event streams) can write safely.
type conn struct {
	c       *websocket.Conn
	mu      sync.Mutex
	watchMu sync.Mutex
	watches map[string]context.CancelFunc // session_id -> stop poller
}

func (cn *conn) stopWatch(sid string) {
	cn.watchMu.Lock()
	if c, ok := cn.watches[sid]; ok {
		c()
		delete(cn.watches, sid)
	}
	cn.watchMu.Unlock()
}

func (cn *conn) writeJSON(ctx context.Context, m serverMsg) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	cn.mu.Lock()
	defer cn.mu.Unlock()
	return cn.c.Write(ctx, websocket.MessageText, data)
}

func (s *Server) handleControl(w http.ResponseWriter, r *http.Request) {
	if !s.authed(w, r) {
		return
	}
	wc, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	// Default read limit is 32 KiB; image uploads (base64) are much larger, so
	// raise it — otherwise upload_image messages fail and drop the connection.
	wc.SetReadLimit(64 << 20) // 64 MiB
	defer wc.Close(websocket.StatusInternalError, "")

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel() // stops all subscribe goroutines when the conn closes

	cn := &conn{c: wc}
	for {
		_, data, err := wc.Read(ctx)
		if err != nil {
			return
		}
		var msg clientMsg
		if err := json.Unmarshal(data, &msg); err != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: "bad message"})
			continue
		}
		s.dispatch(ctx, cn, msg)
	}
}

func (s *Server) dispatch(ctx context.Context, cn *conn, msg clientMsg) {
	switch msg.Type {
	case "list_runs":
		_ = cn.writeJSON(ctx, serverMsg{Type: "runs", Items: s.mgr.List()})

	case "usage":
		_ = cn.writeJSON(ctx, serverMsg{Type: "usage", Usage: usage.Get()})

	case "local_send": // answer a hook-reported session
		// Same delivery as the chat side: type into the tab when it can be
		// reached, and say so plainly when it cannot. This used to park the text
		// for the Stop hook whatever the state of the agent, so an instruction
		// for a closed tab was queued for a process that will never end another
		// turn — and the app was told "local_sent" regardless.
		out := s.deliver(ctx, msg.SessionID, msg.Prompt)
		if !out.Delivered {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: out.Reason})
			return
		}
		_ = cn.writeJSON(ctx, serverMsg{Type: "local_sent", ID: msg.SessionID, Via: out.Via})

	case "local_key": // send a named key/chord to a hook-reported tmux session
		pane := s.inbox.PaneForSession(msg.SessionID)
		if pane == "" {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: "session not controllable (run it inside tmux)"})
			return
		}
		_ = tmux.SendKey(pane, msg.Key)
		_ = cn.writeJSON(ctx, serverMsg{Type: "local_sent", ID: msg.SessionID})

	case "local_choose": // pick option N in a hook-reported session's menu
		pane := s.inbox.PaneForSession(msg.SessionID)
		if pane == "" {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: "session not controllable (run it inside tmux)"})
			return
		}
		_ = tmux.Choose(pane, msg.OptionIndex)
		_ = cn.writeJSON(ctx, serverMsg{Type: "local_sent", ID: msg.SessionID})

	case "session_transcript": // full conversation from the Claude Code transcript
		path := s.inbox.TranscriptForSession(msg.SessionID)
		_ = cn.writeJSON(ctx, serverMsg{Type: "session_transcript", ID: msg.SessionID,
			InboxItems: inbox.TranscriptEvents(path, 1200)})

	case "watch_session": // poll the tmux pane's live status line while viewing
		s.watchSession(ctx, cn, msg.SessionID)

	case "unwatch_session":
		cn.stopWatch(msg.SessionID)

	case "create_run":
		var run *orchestrator.Run
		var err error
		switch {
		case msg.ResumeSessionID != "":
			// Adopt a terminal/Local session's conversation as a structured App
			// run by resuming its provider session id in the same directory.
			run, err = s.mgr.Resume(msg.Provider, msg.Prompt, msg.Cwd, msg.ResumeSessionID)
		case msg.Continue:
			run, err = s.mgr.Continue(msg.Provider, msg.Prompt, msg.Cwd)
		default:
			run, err = s.mgr.Create(msg.Provider, msg.Prompt, msg.Cwd)
		}
		if err != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: err.Error()})
			return
		}
		_ = cn.writeJSON(ctx, serverMsg{Type: "created", ID: run.ID})

	case "resume_run":
		// Follow-up continues the SAME run (one conversation), so the new turn's
		// events stream to clients still subscribed to that run id.
		run, err := s.mgr.FollowUp(msg.PrevRunID, msg.Prompt)
		if err != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: err.Error()})
			return
		}
		_ = cn.writeJSON(ctx, serverMsg{Type: "resumed", ID: run.ID})

	case "cancel":
		if err := s.mgr.Cancel(msg.ID); err != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: err.Error()})
			return
		}
		_ = cn.writeJSON(ctx, serverMsg{Type: "cancelled", ID: msg.ID})

	case "delete_run":
		if err := s.mgr.Delete(msg.ID); err != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: err.Error()})
			return
		}
		_ = cn.writeJSON(ctx, serverMsg{Type: "deleted", ID: msg.ID})

	case "subscribe":
		s.subscribe(ctx, cn, msg.RunID, msg.Since)

	case "respond":
		if err := s.cps.Resolve(msg.CheckpointID, checkpoints.Response(msg.Response)); err != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: err.Error()})
			return
		}
		_ = cn.writeJSON(ctx, serverMsg{Type: "responded", ID: msg.CheckpointID})

	case "term_list":
		_ = cn.writeJSON(ctx, serverMsg{Type: "term_sessions", TermItems: s.term.List()})

	case "term_create":
		cmd := msg.Cmd
		if msg.TmuxName != "" { // tmux-backed = persistent across daemon restarts
			ac, err := tmux.AttachCmd(msg.TmuxName)
			if err != nil {
				_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: err.Error()})
				return
			}
			cmd = ac
		}
		sess, err := s.term.Create(cmd, msg.Rows, msg.Cols)
		if err != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: err.Error()})
			return
		}
		_ = cn.writeJSON(ctx, serverMsg{Type: "term_created", ID: sess.ID})

	case "register_push":
		if err := s.pusher.AddToken(msg.DeviceToken); err != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: err.Error()})
			return
		}
		_ = cn.writeJSON(ctx, serverMsg{Type: "push_registered"})

	case "inbox_list":
		_ = cn.writeJSON(ctx, serverMsg{Type: "inbox_items", InboxItems: s.inbox.Recent(100)})

	case "subscribe_inbox":
		s.subscribeInbox(ctx, cn)

	case "tmux_list":
		sessions, err := tmux.List()
		if err != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: err.Error()})
			return
		}
		_ = cn.writeJSON(ctx, serverMsg{Type: "tmux_sessions", TmuxItems: sessions})

	case "tmux_kill":
		if err := tmux.Kill(msg.TmuxName); err != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: err.Error()})
			return
		}
		sessions, _ := tmux.List()
		_ = cn.writeJSON(ctx, serverMsg{Type: "tmux_sessions", TmuxItems: sessions})

	// tmux windows ⇄ app tabs. Each of these replies with the fresh window list.
	case "tmux_windows":
		ws, err := tmux.ListWindows(msg.TmuxName)
		if err != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: err.Error()})
			return
		}
		_ = cn.writeJSON(ctx, serverMsg{Type: "tmux_windows", Session: msg.TmuxName, TmuxWindows: ws})

	case "tmux_select_window":
		if err := tmux.SelectWindow(msg.TmuxName, msg.Window); err != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: err.Error()})
			return
		}
		ws, _ := tmux.ListWindows(msg.TmuxName)
		_ = cn.writeJSON(ctx, serverMsg{Type: "tmux_windows", Session: msg.TmuxName, TmuxWindows: ws})

	case "tmux_new_window":
		if err := tmux.NewWindow(msg.TmuxName); err != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: err.Error()})
			return
		}
		ws, _ := tmux.ListWindows(msg.TmuxName)
		_ = cn.writeJSON(ctx, serverMsg{Type: "tmux_windows", Session: msg.TmuxName, TmuxWindows: ws})

	case "tmux_kill_window":
		if err := tmux.KillWindow(msg.TmuxName, msg.Window); err != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: err.Error()})
			return
		}
		ws, _ := tmux.ListWindows(msg.TmuxName)
		_ = cn.writeJSON(ctx, serverMsg{Type: "tmux_windows", Session: msg.TmuxName, TmuxWindows: ws})

	case "term_kill":
		if err := s.term.Kill(msg.ID); err != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: err.Error()})
			return
		}
		_ = cn.writeJSON(ctx, serverMsg{Type: "term_killed", ID: msg.ID})

	case "term_resize":
		if sess, ok := s.term.Get(msg.ID); ok {
			_ = sess.Resize(msg.Rows, msg.Cols)
		}

	case "file_list":
		abs, entries, err := files.List(msg.Path)
		if err != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: err.Error()})
			return
		}
		_ = cn.writeJSON(ctx, serverMsg{Type: "files", Path: abs, Files: entries})

	case "file_read":
		data, truncated, err := files.Read(msg.Path)
		if err != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: err.Error()})
			return
		}
		_ = cn.writeJSON(ctx, serverMsg{
			Type: "file", Path: msg.Path, Bytes: len(data), Truncated: truncated,
			ContentB64: base64.StdEncoding.EncodeToString(data),
		})

	case "file_write":
		var data []byte
		if msg.ContentB64 != "" {
			b, derr := base64.StdEncoding.DecodeString(msg.ContentB64)
			if derr != nil {
				_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: derr.Error()})
				return
			}
			data = b
		} else {
			data = []byte(msg.Content)
		}
		if err := files.Write(msg.Path, data); err != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: err.Error()})
			return
		}
		_ = cn.writeJSON(ctx, serverMsg{Type: "file_written", Path: msg.Path, Bytes: len(data)})

	case "git_diff":
		status, diff, ok := files.GitChanges(msg.Path)
		if !ok {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: "not a git repository"})
			return
		}
		_ = cn.writeJSON(ctx, serverMsg{Type: "git_diff", Path: msg.Path, Status: status, Diff: diff})

	case "upload_image":
		b, derr := base64.StdEncoding.DecodeString(msg.ContentB64)
		if derr != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: derr.Error()})
			return
		}
		ext := msg.Path // reuse Path field to carry the extension (e.g. ".png")
		if ext == "" {
			ext = ".png"
		}
		p, werr := files.SaveUpload(b, ext)
		if werr != nil {
			_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: werr.Error()})
			return
		}
		_ = cn.writeJSON(ctx, serverMsg{Type: "uploaded", Path: p})

	default:
		_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: "unknown type: " + msg.Type})
	}
}

// subscribe replays a run's events since `since`, then streams live events.
// Bus subscription happens before replay so no event is missed; overlap is
// deduped by sequence.
func (s *Server) subscribe(ctx context.Context, cn *conn, runID string, since int64) {
	run, ok := s.mgr.Get(runID)
	if !ok {
		_ = cn.writeJSON(ctx, serverMsg{Type: "error", Error: "run not found"})
		return
	}
	ch, cancel := s.mgr.Bus().Subscribe(runID, 256)

	var lastSeq int64
	for _, e := range run.EventsSince(since) {
		ev := e
		_ = cn.writeJSON(ctx, serverMsg{Type: "event", Event: &ev})
		lastSeq = ev.Seq
	}

	go func() {
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case e, open := <-ch:
				if !open {
					return
				}
				if e.Seq <= lastSeq {
					continue
				}
				ev := e
				if err := cn.writeJSON(ctx, serverMsg{Type: "event", Event: &ev}); err != nil {
					return
				}
			}
		}
	}()
}

// subscribeInbox streams the unified inbox: existing items first, then live.
func (s *Server) subscribeInbox(ctx context.Context, cn *conn) {
	ch, cancel := s.inbox.Subscribe(128)
	// Send the backlog as ONE snapshot (replace) rather than N appends: on a
	// reconnect this avoids duplicating items, and the whole per-session-retained
	// history arrives intact so an open conversation doesn't lose its older turns.
	_ = cn.writeJSON(ctx, serverMsg{Type: "inbox_items", InboxItems: s.inbox.Recent(1500)})
	go func() {
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case e, open := <-ch:
				if !open {
					return
				}
				ev := e
				if err := cn.writeJSON(ctx, serverMsg{Type: "inbox", InboxEvent: &ev}); err != nil {
					return
				}
			}
		}
	}()
}

// handleTerminal streams a run's raw terminal output: replay scrollback, then
// live bytes. Output-only for now (the copied runtime does not accept PTY
// input); client writes are drained to detect close.
func (s *Server) handleTerminal(w http.ResponseWriter, r *http.Request) {
	if !s.authed(w, r) {
		return
	}
	run, ok := s.mgr.Get(r.URL.Query().Get("id"))
	if !ok {
		http.Error(w, "run not found", http.StatusNotFound)
		return
	}
	wc, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer wc.Close(websocket.StatusNormalClosure, "")
	ctx := r.Context()

	if snap := run.Scrollback(); len(snap) > 0 {
		if err := wc.Write(ctx, websocket.MessageBinary, snap); err != nil {
			return
		}
	}

	out, unsub := run.SubscribeTerminal()
	defer unsub()

	// Drain client input (ignored) so a client close unblocks the writer.
	go func() {
		for {
			if _, _, err := wc.Read(ctx); err != nil {
				return
			}
		}
	}()

	for chunk := range out {
		if err := wc.Write(ctx, websocket.MessageBinary, chunk); err != nil {
			return
		}
	}
}

// handleTermData is the bidirectional terminal-session channel: replay
// scrollback, stream live output, and write client input back into the PTY.
func (s *Server) handleTermData(w http.ResponseWriter, r *http.Request) {
	if !s.authed(w, r) {
		return
	}
	id := r.URL.Query().Get("id")
	sess, ok := s.term.Get(id)
	if !ok {
		http.Error(w, "terminal session not found", http.StatusNotFound)
		return
	}
	wc, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer wc.Close(websocket.StatusNormalClosure, "")
	// A tmux-attach term is just a viewer for a persistent tmux session: when the
	// client disconnects, kill this attach so its tmux client goes away instead
	// of lingering as a zombie (many zombies at different sizes garble the phone
	// under window-size). The tmux session itself survives.
	if sess.IsTTYApp() {
		defer s.term.Kill(id)
	}
	ctx := r.Context()

	// Atomically snapshot scrollback + subscribe so the replay and the live
	// stream join with no missing/duplicated bytes. Each app attach is a fresh
	// session (new PTY), so the ring holds exactly this attach's clean paint.
	snap, out, unsub := sess.SubscribeWithSnapshot()
	defer unsub()

	if len(snap) > 0 {
		// Strip capability-probe queries from the replay so the re-attaching
		// client doesn't auto-answer them (which leaks as garbage on the prompt).
		snap = termsession.SanitizeReplay(snap)
		if err := wc.Write(ctx, websocket.MessageBinary, snap); err != nil {
			return
		}
	}

	go func() {
		for chunk := range out {
			if err := wc.Write(ctx, websocket.MessageBinary, chunk); err != nil {
				return
			}
		}
	}()

	// Client bytes -> PTY (keyboard input).
	for {
		_, data, err := wc.Read(ctx)
		if err != nil {
			return
		}
		if err := sess.Write(data); err != nil {
			return
		}
	}
}
