package openclaw

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/liliang-cn/anywhered/internal/inbox"
	"github.com/liliang-cn/anywhered/internal/iterm"
	"github.com/liliang-cn/anywhered/internal/notify"
	"github.com/liliang-cn/anywhered/internal/reach"
)

// Config is ~/.anywhere/openclaw.json. A missing file disables the relay.
//
//	{ "session_key": "agent:main:openclaw-weixin:direct:xxx@im.wechat" }
//
// SessionKey names the OpenClaw conversation to post into; find yours with
// `openclaw mcp serve` + conversations_list, or the OpenClaw dashboard.
type Config struct {
	SessionKey string   `json:"session_key"`
	Command    string   `json:"command"`
	Args       []string `json:"args"`
}

// maxNoticeRunes bounds a notification. It is set well above any normal reply
// so messages arrive whole; the limit exists only so a runaway transcript can't
// be rejected by the channel as oversized.
const maxNoticeRunes = 6000

// DefaultCommand / DefaultArgs launch OpenClaw's MCP channel bridge.
var (
	DefaultCommand = "openclaw"
	DefaultArgs    = []string{"mcp", "serve", "--claude-channel-mode", "off"}
)

// LoadConfig reads the relay config. A missing file returns (nil, false, nil).
func LoadConfig(path string) (*Config, bool, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read openclaw config: %w", err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, false, fmt.Errorf("parse openclaw config: %w", err)
	}
	if strings.TrimSpace(cfg.SessionKey) == "" {
		return nil, false, fmt.Errorf("openclaw config missing session_key")
	}
	if cfg.Command == "" {
		cfg.Command = DefaultCommand
	}
	if len(cfg.Args) == 0 {
		cfg.Args = append([]string(nil), DefaultArgs...)
	}
	return &cfg, true, nil
}

// Relay pushes agent events into an OpenClaw conversation.
//
// It is deliberately one-way. Reading the conversation to guess which messages
// were meant for an agent produced a second thing answering you — competing
// with the chat assistant — and needed trigger words, dedupe and time windows
// to paper over the guesswork. Inbound now goes through the MCP tools
// (internal/mcpserver) instead, where the assistant decides what you meant.
// This side only does what MCP cannot: speak first.
type Relay struct {
	cfg   *Config
	ib    *inbox.Inbox
	watch *watcher
	// quiet remembers which terminals could not be read, so the warning is said
	// once rather than every minute for the lifetime of an unreachable tab.
	quiet map[string]bool
	// fed carries events that do not come from the inbox: runs this daemon
	// started itself, with no terminal and no hook to report them.
	fed chan inbox.Event
}

// NewRelay wires a relay. Call Run to start it.
func NewRelay(cfg *Config, ib *inbox.Inbox) *Relay {
	return &Relay{cfg: cfg, ib: ib, watch: newWatcher(), quiet: map[string]bool{},
		fed: make(chan inbox.Event, fedDepth)}
}

// fedDepth bounds events waiting for a connected bridge. They are a run's
// start and end, a few per task, so this covers a long reconnect.
const fedDepth = 256

// Feed hands the relay an event from outside the inbox.
//
// The inbox is filled by agents' own hooks, and only Claude Code and Codex have
// hooks to fill it with. A run the daemon started headlessly — kimi, opencode,
// hermes, pi, copilot, goose — reports through the orchestrator instead, and
// arrives here. Writing those into the inbox would have shown each one twice
// in the app, once as a run and once as a terminal session it is not.
//
// Never blocks: the caller is a run's own goroutine, which must not stall on a
// chat channel that is down. A full queue drops the event and says so.
func (r *Relay) Feed(ev inbox.Event) {
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = time.Now()
	}
	select {
	case r.fed <- ev:
	default:
		log.Printf("openclaw relay: dropped a %s notice for %s, %d already waiting", ev.Type, ev.Agent, fedDepth)
	}
}

// Run keeps the relay alive until ctx is cancelled, reconnecting on failure.
//
// Not every failure is transient. A bridge that will not start — the wrong
// Node version, a broken plugin, a bad config — fails identically forever, and
// retrying every fifteen seconds turns the log into a wall of the same line,
// which is where a real message goes to hide. So the wait grows and a repeat of
// the same error is counted rather than reprinted.
func (r *Relay) Run(ctx context.Context) {
	wait, last, repeats := reconnectMin, "", 0
	for {
		err := r.session(ctx)
		if err != nil && ctx.Err() == nil {
			if msg := err.Error(); msg == last {
				repeats++
				// Say something occasionally, so a permanently broken relay is still
				// visible to anyone reading the log rather than silently absent.
				if repeats%10 == 0 {
					log.Printf("openclaw relay: still failing (%d times): %v (retrying in %v)", repeats+1, err, wait)
				}
			} else {
				last, repeats = msg, 0
				log.Printf("openclaw relay: %v (retrying in %v)", err, wait)
			}
			if wait < reconnectMax {
				wait *= 2
			}
		} else {
			wait, last, repeats = reconnectMin, "", 0
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// How long to wait before rebuilding a failed bridge. The floor keeps a brief
// hiccup brief; the ceiling keeps a permanent breakage from being a busy loop.
const (
	reconnectMin = 15 * time.Second
	reconnectMax = 5 * time.Minute
)

// session runs one connected lifetime of the bridge.
func (r *Relay) session(ctx context.Context) error {
	bridge, err := Start(ctx, r.cfg.Command, r.cfg.Args)
	if err != nil {
		return err
	}
	defer bridge.Close()
	// The configured key may not be deliverable as written; ask the channel.
	key := bridge.SendableKey(ctx, r.cfg.SessionKey)
	if key != r.cfg.SessionKey {
		log.Printf("openclaw relay: using recipient as the channel spells it (%s), not the configured %s",
			key, r.cfg.SessionKey)
	}
	log.Printf("openclaw relay: connected (session_key=%s)", key)

	events, unsubscribe := r.ib.Subscribe(64)
	defer unsubscribe()

	// Silence is the only evidence of a network error, a crash or a hang: those
	// produce no event to subscribe to, so they have to be looked for on a clock.
	watch := time.NewTicker(watchEvery)
	defer watch.Stop()
	// A refused notice waits in the outbox, so something has to come back for it
	// sooner than the watch tick.
	retry := time.NewTicker(2 * time.Second)
	defer retry.Stop()

	var out outbox
	flush := func() { out.flush(ctx, bridge.Send, key, time.Now()) }

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-retry.C:
			flush()
		case <-watch.C:
			// Muted means muted: the watcher is not asked, because asking marks what
			// it found as already reported — and it is told it was not looking, so
			// that turning notifications back on starts a fresh watch instead of
			// replaying everything that went quiet during the mute.
			if now := time.Now(); muted(now) {
				r.watch.pause(now)
			} else {
				for _, notice := range r.silences(ctx, now) {
					out.add(notice, now)
				}
			}
			flush()
		case ev, ok := <-events:
			if !ok {
				return nil
			}
			if muted(time.Now()) {
				continue
			}
			if text := r.announce(ev); text != "" {
				out.add(text, time.Now())
				flush()
			}
		case ev := <-r.fed:
			if muted(time.Now()) {
				continue
			}
			if text := r.announce(ev); text != "" {
				out.add(text, ev.OccurredAt)
				flush()
			}
		}
	}
}

// muted reports whether notices are switched off right now.
//
// The switch is read per notice rather than cached: it is changed from another
// process (the MCP server), and "别吵我" has to take effect on the notice being
// prepared, not on the next reconnect. Notices arrive a few times a minute, so
// the read costs nothing.
//
// Anything already accepted by the outbox still goes out. Muting stops new
// notices; it does not un-say something halfway delivered.
func muted(now time.Time) bool { return !notify.Load().Active(now) }

// silences asks the watcher which agents have gone quiet for too long, letting
// it read the screen of any that have.
func (r *Relay) silences(ctx context.Context, now time.Time) []string {
	feed := r.ib.Recent(watchWindow)
	peek := func(tty string) string {
		out, err := iterm.Screen(ctx, tty)
		if err == nil && strings.TrimSpace(out) != "" {
			return out
		}
		// Reading failed, or the tab is not one iTerm2 has — an agent in
		// Terminal.app or over ssh has a tty that no window here answers for. Say
		// so once per terminal: without the screen this falls back to judging by
		// silence alone, which is twelve minutes slower and cannot tell a network
		// retry from a long build. Swallowing it made that degradation invisible.
		if !r.quiet[tty] {
			r.quiet[tty] = true
			log.Printf("openclaw relay: cannot read the screen of %s (%v) — that agent's trouble "+
				"can only be guessed at from silence", tty, err)
		}
		return ""
	}
	return r.watch.check(snapshots(feed, reach.AgentTTYs()), now, peek)
}

// watchWindow is how much of the feed the watcher reads. It only needs each
// session's latest event, but terminal ownership is decided across the whole
// window, so it matches the delivery path's.
const watchWindow = 2000

// announce formats an inbox event for chat, or returns "" to stay quiet. Only
// the moments a human actually needs are forwarded; tool-level chatter would be
// unreadable in a chat app.
func (r *Relay) announce(ev inbox.Event) string {
	var head string
	switch ev.Type {
	case "Stop", "SubagentStop":
		// A turn ending says the agent stopped talking, nothing more. It may have
		// finished the work, refused it, or explained why it did nothing — the body
		// below is the only thing that knows which, so the header must not claim a
		// result. ("干完了" over a reply that opened with "没做。" is how this was
		// caught.) The one thing worth calling out is a turn that ended badly,
		// which would otherwise read like any other reply.
		head = "💬 回复"
		if failed(ev.Text) || failed(ev.Summary) {
			head = "⚠️ 出错"
		}
	case "StopFailure":
		// Said outright rather than left to failed() to spot in the text: the
		// agent did not get to reply at all, so there may be no text to read —
		// "LLM not set", a revoked login, a model the CLI is too old for.
		head = "⚠️ 出错"
	case "Notification", "human_input_required":
		head = "🔔 需要你"
		if failed(ev.Summary) {
			head = "⚠️ 出错"
		}
	case "SessionStart":
		head = "▶️ 开工"
	case "SlashCommand":
		// Worth its own notice: /compact and /clear end no turn, so Stop never
		// fires for them and this is the only trace they leave in chat.
		head = "⌘ " + ev.Tool
	default:
		return ""
	}

	// Prefer the full turn text over Summary, which the hook clips to a headline
	// for list views. In chat you are reading the reply itself, not scanning a
	// list, so a clipped version just forces a round-trip to ask for the rest.
	body := strings.TrimSpace(ev.Text)
	if body == "" {
		body = strings.TrimSpace(ev.Summary)
	}
	if ev.Type == "SlashCommand" {
		// The header already names the command; keep only its arguments, and say
		// nothing more when it had none.
		body = strings.TrimSpace(strings.TrimPrefix(body, ev.Tool))
	}
	// Header on its own line so the reply below keeps its own formatting.
	msg := fmt.Sprintf("%s [%s]", head, label(ev.Agent, ev.Cwd))
	if body != "" {
		msg += "\n\n" + forChat(truncate(body, maxNoticeRunes))
	}
	if len(ev.Options) > 0 {
		msg += "\n选项: " + strings.Join(ev.Options, " / ")
	}
	return msg
}

// sendFunc posts one message into an OpenClaw conversation.
type sendFunc func(ctx context.Context, sessionKey, text string) error

// outbox holds notices the channel has refused, and keeps trying.
//
// The WeChat channel rejects a send with "sendMessage ret=-2 errmsg=prepare
// failed" while it is busy, and an earlier version gave up after three attempts
// across six seconds and dropped the message. Measured against the real channel
// that is far too impatient: refusals were seen to persist for a minute or more,
// and every one of them silently cost a notification — which is the entire
// product. Notices now wait their turn instead.
//
// Order is preserved: a reply that arrives before the question it answers reads
// as nonsense, so the queue is strictly first-in-first-out and a failure blocks
// the ones behind it rather than letting them overtake.
type outbox struct {
	pending []queued
	next    time.Time     // earliest next attempt
	backoff time.Duration // grows while the channel keeps refusing
}

// queued is one notice waiting its turn, with when it was worth saying.
type queued struct {
	text string
	at   time.Time
}

// outboxLimits bound the wait and the memory.
const (
	outboxFirstBackoff = 2 * time.Second
	outboxMaxBackoff   = time.Minute
	// Deep enough to ride out a long outage, shallow enough that a channel which
	// is never coming back cannot grow without bound.
	outboxDepth = 200
	// How long a notice is still worth sending. Observed against the real
	// channel: a refusal ran for minutes and forty-three notices banked up, all
	// of which would have arrived at once the moment it recovered — a wall of
	// "干完了" for turns that finished half an hour ago. Waiting is right; waiting
	// forever is not. Past this, the notice is history rather than news, and the
	// event is still in the app either way.
	outboxStale = 15 * time.Minute
)

// add queues a notice, dropping the oldest if the channel has been down long
// enough to fill the queue. Dropping the oldest keeps the most recent state,
// which is what someone reading later actually wants.
func (o *outbox) add(text string, now time.Time) {
	o.pending = append(o.pending, queued{text: text, at: now})
	if len(o.pending) > outboxDepth {
		dropped := len(o.pending) - outboxDepth
		o.pending = o.pending[dropped:]
		log.Printf("openclaw relay: outbox full, dropped %d oldest notice(s)", dropped)
	}
}

// flush sends what it can, stopping at the first refusal so order holds.
func (o *outbox) flush(ctx context.Context, send sendFunc, sessionKey string, now time.Time) {
	// Discard what has gone stale before trying, so a recovering channel delivers
	// what is current instead of replaying the outage.
	if fresh := o.dropStale(now); fresh > 0 {
		log.Printf("openclaw relay: dropped %d notice(s) older than %v", fresh, outboxStale)
	}
	for len(o.pending) > 0 {
		if now.Before(o.next) {
			return
		}
		if err := send(ctx, sessionKey, o.pending[0].text); err != nil {
			if o.backoff == 0 {
				o.backoff = outboxFirstBackoff
			} else if o.backoff < outboxMaxBackoff {
				o.backoff *= 2
			}
			if o.backoff > outboxMaxBackoff {
				o.backoff = outboxMaxBackoff
			}
			o.next = now.Add(o.backoff)
			log.Printf("openclaw relay: channel refused a notice (%v); %d waiting, retrying in %v",
				err, len(o.pending), o.backoff)
			return
		}
		o.pending = o.pending[1:]
		o.backoff, o.next = 0, time.Time{}
	}
}

// dropStale removes notices too old to be worth sending, returning how many.
func (o *outbox) dropStale(now time.Time) int {
	kept := o.pending[:0]
	for _, q := range o.pending {
		if now.Sub(q.at) <= outboxStale {
			kept = append(kept, q)
		}
	}
	dropped := len(o.pending) - len(kept)
	o.pending = kept
	return dropped
}

// label names the agent a notice is about: which project, and which CLI is
// running in it. The CLI matters because more than one kind reports here —
// claude-code and codex today, others later — and "roma said X" is ambiguous
// once two different agents can be working in the same checkout.
func label(agent, cwd string) string {
	project := projectName(cwd)
	if agent == "" {
		return project
	}
	return project + " · " + agentName(agent)
}

// agentNames maps the identifier an agent reports itself under to the name it
// is known by. The identifiers are wire values chosen for matching, not for
// reading; a person scanning notifications on a phone should see the product.
var agentNames = map[string]string{
	"claude-code":  "Claude Code",
	"claude":       "Claude Code",
	"codex":        "Codex",
	"chatgpt":      "ChatGPT",
	"gemini":       "Gemini",
	"qwen":         "Qwen",
	"cursor":       "Cursor",
	"cursor-agent": "Cursor",
	"gemini-cli":   "Gemini",
	"kimi":         "Kimi",
	"opencode":     "OpenCode",
	"hermes":       "Hermes",
	"pi":           "Pi",
	"copilot":      "Copilot",
	"goose":        "Goose",
	"agy":          "Antigravity",
}

// agentName renders an agent identifier for a human. An unknown one is shown
// as reported rather than hidden — a new agent should still be identifiable
// before anyone gets around to naming it here.
func agentName(agent string) string {
	if name, ok := agentNames[strings.ToLower(strings.TrimSpace(agent))]; ok {
		return name
	}
	return agent
}

func projectName(cwd string) string {
	cwd = strings.TrimRight(cwd, "/")
	if cwd == "" {
		return "?"
	}
	if i := strings.LastIndex(cwd, "/"); i >= 0 {
		return cwd[i+1:]
	}
	return cwd
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// forChat prepares an agent's reply for a chat app. Chat clients render
// markdown, so headings, lists and code blocks are kept as-is — flattening them
// would throw away exactly the structure that makes a long reply readable.
//
// The one thing that must be repaired is an unbalanced code fence: truncating
// mid-block leaves an opening ``` with no close, and the client then renders
// everything after it as one code blob.
func forChat(s string) string {
	s = strings.TrimSpace(s)
	if countFences(s)%2 == 1 {
		s += "\n```"
	}
	return s
}

// countFences counts the lines that open or close a code block.
func countFences(s string) int {
	n := 0
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			n++
		}
	}
	return n
}
