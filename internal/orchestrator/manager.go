// Package orchestrator is anywhere's lightweight, in-memory replacement for
// agent-as-a-service's SQLite-backed worker. It ties the copied kernel
// (provider + runtime + events) together: create a run, drive the provider
// session inside a PTY, fan structured events out over the bus and raw
// terminal bytes out over each run's terminal subscription.
package orchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/liliang-cn/agentcli/cliagent"
	"github.com/liliang-cn/agentcli/cliagent/pty"
	"github.com/liliang-cn/anywhered/internal/checkpoints"
	"github.com/liliang-cn/anywhered/internal/events"
	"github.com/liliang-cn/anywhered/internal/store"
	"github.com/liliang-cn/anywhered/internal/toolserver"
)

// humanGate adapts checkpoints.Registry to the toolserver.HumanGate interface,
// so the agent's human.await tool blocks on the same registry the /control
// `respond` message resolves.
type humanGate struct{ reg *checkpoints.Registry }

func (h humanGate) Await(ctx context.Context, p toolserver.HumanPending) (map[string]any, error) {
	resp, err := h.reg.Await(ctx, checkpoints.Pending{
		CheckpointID: p.CheckpointID,
		RunID:        p.RunID,
		Stage:        p.Stage,
		Summary:      p.Summary,
		Options:      p.Options,
		Extra:        p.Extra,
	})
	if err != nil {
		return nil, err
	}
	return map[string]any(resp), nil
}

// Notifier receives push-worthy moments (run finished, agent needs approval).
// Implemented by internal/push; nil disables notifications.
type Notifier interface {
	Notify(title, body string, data map[string]string)
}

// RunInfo is the listing DTO for clients.
type RunInfo struct {
	ID        string    `json:"id"`
	Provider  string    `json:"provider"`
	Prompt    string    `json:"prompt"`
	State     string    `json:"state"`
	Cwd       string    `json:"cwd,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	Model     string    `json:"model,omitempty"`
	MCPs      int       `json:"mcps"`
	Memory    int       `json:"memory"`      // CLAUDE.md files
	CtxPct    int       `json:"ctx_percent"` // context window usage 0–100
}

// Manager owns all runs.
type Manager struct {
	reg      *cliagent.Registry
	bus      *events.Bus
	cps      *checkpoints.Registry // optional; enables the HITL human.await tool
	store    *store.Store          // optional; enables persistence across restarts
	notifier Notifier              // optional; push notifications

	mu      sync.Mutex
	runs    map[string]*Run
	counter int
}

// SetNotifier attaches a push notifier (run-finished / approval alerts).
func (m *Manager) SetNotifier(n Notifier) { m.notifier = n }

// NewManager wires the run orchestrator. cps and st may be nil to disable HITL
// and persistence respectively.
func NewManager(reg *cliagent.Registry, bus *events.Bus, cps *checkpoints.Registry, st *store.Store) *Manager {
	return &Manager{reg: reg, bus: bus, cps: cps, store: st, runs: make(map[string]*Run)}
}

// Create starts a new run and returns it immediately; the agent executes in a
// background goroutine.
func (m *Manager) Create(providerName, prompt, cwd string) (*Run, error) {
	return m.create(providerName, prompt, cwd, "", false)
}

// Resume starts a run that resumes a specific provider session id in cwd —
// used to adopt a terminal/Local session's conversation as a structured run.
func (m *Manager) Resume(providerName, prompt, cwd, sessionID string) (*Run, error) {
	return m.create(providerName, prompt, cwd, sessionID, false)
}

// Continue starts a run that resumes the most recent conversation in cwd
// (claude-code's -c/--continue), without needing a session id.
func (m *Manager) Continue(providerName, prompt, cwd string) (*Run, error) {
	return m.create(providerName, prompt, cwd, "", true)
}

// FollowUp continues a finished run *in place*: it re-arms the same run with the
// provider's native session resume and a new prompt, so the whole back-and-forth
// stays in one run (one conversation) instead of spawning a fresh run per turn.
func (m *Manager) FollowUp(runID, prompt string) (*Run, error) {
	run, ok := m.Get(runID)
	if !ok {
		return nil, fmt.Errorf("run %s not found", runID)
	}
	if run.State() == StateRunning {
		return nil, fmt.Errorf("run %s is still running", runID)
	}
	prov, err := m.reg.Get(run.Provider)
	if err != nil {
		return nil, err
	}
	sid := run.SessionID()
	if sid == "" {
		return nil, fmt.Errorf("run %s has no session id to resume", runID)
	}
	ctx, cancel := context.WithCancel(context.Background())
	run.beginFollowUp(sid, cancel)
	m.saveMeta(run)
	go m.drive(ctx, run, prov, prompt) // drive() emits the user.prompt echo
	return run, nil
}

func (m *Manager) create(providerName, prompt, cwd, resumeSessionID string, continueLast bool) (*Run, error) {
	prov, err := m.reg.Get(providerName)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.counter++
	id := fmt.Sprintf("r%d", m.counter)
	m.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	run := newRun(id, providerName, prompt, cwd, resumeSessionID, continueLast, cancel)

	m.mu.Lock()
	m.runs[id] = run
	m.mu.Unlock()

	m.saveMeta(run)
	go m.drive(ctx, run, prov, prompt)
	return run, nil
}

// publish stamps + records the event on the run, fans it out live, and
// persists it if a store is configured.
func (m *Manager) publish(run *Run, typ string, payload map[string]any) {
	e := run.appendEvent(typ, payload)
	m.bus.Publish(e)
	if m.store != nil {
		_ = m.store.AppendEvent(run.ID, e)
	}
	m.maybeNotify(run, typ, payload)
}

// maybeNotify fires a push notification for the few user-facing moments.
func (m *Manager) maybeNotify(run *Run, typ string, payload map[string]any) {
	if m.notifier == nil {
		return
	}
	data := map[string]string{"run_id": run.ID}
	switch typ {
	case events.TypeRunCompleted:
		m.notifier.Notify("任务完成 ✅", trim(run.Prompt, 80), data)
	case events.TypeRunFailed:
		m.notifier.Notify("任务失败 ⚠️", trim(run.Prompt, 80), data)
	case events.TypeHumanInputRequired:
		if cid, ok := payload["checkpoint_id"].(string); ok {
			data["checkpoint_id"] = cid
		}
		summary, _ := payload["summary"].(string)
		m.notifier.Notify("需要你批准", trim(summary, 80), data)
	}
}

// captureStats pulls live session stats (model, MCP/CLAUDE.md counts, context
// token usage) out of a provider event payload's raw object.
func captureStats(run *Run, payload map[string]any) {
	raw, ok := payload["raw"].(map[string]any)
	if !ok {
		return
	}
	if raw["subtype"] == "init" {
		model, _ := raw["model"].(string)
		run.setInitInfo(model, lenOfAny(raw["mcp_servers"]), lenOfAny(raw["memory_paths"]))
	}
	if u, ok := raw["usage"].(map[string]any); ok {
		run.setContextTokens(intOf(u["input_tokens"]) +
			intOf(u["cache_read_input_tokens"]) + intOf(u["cache_creation_input_tokens"]))
	}
}

func lenOfAny(v any) int {
	if a, ok := v.([]any); ok {
		return len(a)
	}
	return 0
}

func intOf(v any) int {
	if f, ok := v.(float64); ok {
		return int(f)
	}
	return 0
}

func trim(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// saveMeta persists the run's current metadata (best-effort).
func (m *Manager) saveMeta(run *Run) {
	if m.store == nil {
		return
	}
	_ = m.store.SaveMeta(store.RunRecord{
		ID:        run.ID,
		Provider:  run.Provider,
		Prompt:    run.Prompt,
		Cwd:       run.Cwd,
		State:     run.State(),
		SessionID: run.SessionID(),
		CreatedAt: time.Now(),
	})
}

// Restore rebuilds historical runs loaded from disk so clients can still list
// and replay them after a restart. Runs left "running" become "interrupted".
func (m *Manager) Restore(loaded []store.LoadedRun) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, lr := range loaded {
		state := lr.Meta.State
		if state == StateRunning {
			state = StateInterrupted
		}
		run := newHistoricalRun(lr.Meta.ID, lr.Meta.Provider, lr.Meta.Prompt, lr.Meta.Cwd, state, lr.Meta.SessionID, lr.Events, lr.Scrollback)
		m.runs[run.ID] = run
		if n := parseRunNum(lr.Meta.ID); n > m.counter {
			m.counter = n // avoid id collisions with restored runs
		}
	}
}

// parseRunNum extracts N from an id like "r12"; returns 0 on mismatch.
func parseRunNum(id string) int {
	var n int
	if _, err := fmt.Sscanf(id, "r%d", &n); err != nil {
		return 0
	}
	return n
}

func (m *Manager) drive(ctx context.Context, run *Run, prov cliagent.Provider, prompt string) {
	defer run.closeTerminal()

	// Echo the user's message first so every turn (initial create/resume AND
	// follow-ups) shows the prompt in order, above the response it triggers.
	if prompt != "" {
		m.publish(run, events.TypeUserPrompt, map[string]any{"text": prompt})
	}
	m.publish(run, events.TypeRunStarted, map[string]any{"provider": run.Provider})

	// HITL: stand up a per-run tool server exposing human.await. The provider
	// (claude-code) reads AAS_TOOL_SOCKET and wires the MCP bridge to it, so
	// the agent can pause for approval mid-run.
	// Mark app-launched runs so their hooks self-suppress (no duplicate "Local").
	reqEnv := map[string]string{"ANYWHERE_APP_RUN": run.ID}
	extraMCP := map[string]any{}
	if m.cps != nil && run.Cwd != "" {
		sock := filepath.Join(os.TempDir(), "aw-"+run.ID+".sock")
		ts, terr := toolserver.New(sock, toolserver.Config{
			RunID: run.ID,
			Human: humanGate{m.cps},
			Emit:  func(typ string, payload map[string]any) { m.publish(run, typ, payload) },
		})
		if terr == nil {
			ts.Start()
			defer ts.Stop(context.Background())
			reqEnv["AAS_TOOL_SOCKET"] = sock
			// agentcli no longer sniffs AAS_TOOL_SOCKET; inject the per-run
			// human.await MCP bridge explicitly (it connects via --socket).
			if exe, eerr := os.Executable(); eerr == nil {
				extraMCP["aas"] = map[string]any{
					"command": exe,
					"args":    []string{"mcp-bridge", "--socket", sock},
				}
			}
		}
	}

	sess := prov.NewSession()
	spec, err := sess.BuildCommand(ctx, cliagent.Request{
		RunID:           run.ID,
		Mode:            "headless-code", // providers that validate mode (claude-code) need it
		Prompt:          prompt,
		WorkspacePath:   run.Cwd,
		Env:             reqEnv,
		ResumeSessionID: run.resumeSessionID,
		Continue:        run.continueLast,
		PermissionMode:  cliagent.PermissionBypass,
		Sandbox:         false,
		ExtraMCPServers: extraMCP,
	})
	if err != nil {
		run.setState(StateFailed)
		m.publish(run, events.TypeRunFailed, map[string]any{"error": err.Error()})
		return
	}

	onChunk := func(chunk []byte) {
		run.writeTerminal(chunk) // raw bytes -> scrollback + live terminal
		evts, perr := sess.ParseChunk(chunk)
		if perr != nil {
			m.publish(run, events.TypeAgentError, map[string]any{"error": perr.Error()})
			return
		}
		for _, ev := range evts {
			captureStats(run, ev.Payload)
			m.publish(run, ev.Type, ev.Payload)
		}
	}

	res, runErr := pty.Run(ctx, pty.Command{Argv: spec.Argv, Env: spec.Env, WorkDir: spec.WorkDir}, onChunk)

	finalRes, finalEvents, _ := sess.Finalize(context.Background(), res.Output, res.ExitCode)
	for _, ev := range finalEvents {
		m.publish(run, ev.Type, ev.Payload)
	}
	run.setSessionID(sess.SessionID()) // capture for --resume

	switch {
	case ctx.Err() != nil:
		run.setState(StateCancelled)
		m.publish(run, events.TypeRunCancelled, nil)
	case runErr != nil:
		run.setState(StateFailed)
		m.publish(run, events.TypeRunFailed, map[string]any{"error": runErr.Error()})
	case finalRes.ExitCode != 0:
		run.setState(StateFailed)
		m.publish(run, events.TypeRunFailed, map[string]any{"exit_code": finalRes.ExitCode, "summary": finalRes.Summary})
	default:
		run.setState(StateCompleted)
		m.publish(run, events.TypeRunCompleted, map[string]any{"summary": finalRes.Summary})
	}
	m.publish(run, events.TypeTerminalExit, map[string]any{"exit_code": finalRes.ExitCode})

	// Persist final state + session id + scrollback for restart recovery.
	m.saveMeta(run)
	if m.store != nil {
		_ = m.store.SaveScrollback(run.ID, run.Scrollback())
	}
}

func (m *Manager) Get(id string) (*Run, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.runs[id]
	return r, ok
}

func (m *Manager) List() []RunInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]RunInfo, 0, len(m.runs))
	for _, r := range m.runs {
		st := r.Stat()
		out = append(out, RunInfo{ID: r.ID, Provider: r.Provider, Prompt: r.Prompt,
			State: r.State(), Cwd: r.Cwd, UpdatedAt: r.UpdatedAt(),
			Model: st.Model, MCPs: st.MCPs, Memory: st.Memory, CtxPct: st.CtxPercent})
	}
	return out
}

// Cancel signals the run's context; the drive goroutine transitions state.
func (m *Manager) Cancel(id string) error {
	m.mu.Lock()
	r, ok := m.runs[id]
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("run %s not found", id)
	}
	r.cancel()
	return nil
}

// Delete removes a run from the registry (cancelling it first if running) and
// erases its persisted history.
func (m *Manager) Delete(id string) error {
	m.mu.Lock()
	r, ok := m.runs[id]
	if ok {
		delete(m.runs, id)
	}
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("run %s not found", id)
	}
	r.cancel()
	if m.store != nil {
		_ = m.store.Delete(id)
	}
	return nil
}

// Bus exposes the event bus so the server can subscribe to live events.
func (m *Manager) Bus() *events.Bus { return m.bus }
