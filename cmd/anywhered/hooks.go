package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/liliang-cn/agentcli/hooks"
	"github.com/liliang-cn/anywhered/internal/config"
	"github.com/liliang-cn/anywhered/internal/inbox"
)

// hookURL is where `anywhered hook` posts events, including the pairing token
// the daemon requires. Override the base with ANYWHERE_HOOK_URL.
func hookURL() string {
	base := os.Getenv("ANYWHERE_HOOK_URL")
	if base == "" {
		base = "http://127.0.0.1:47823/hook"
	}
	if tok, err := config.Token(); err == nil && tok != "" {
		sep := "?"
		if strings.Contains(base, "?") {
			sep = "&"
		}
		base += sep + "token=" + tok
	}
	return base
}

// runHook implements `anywhered hook <EventName>`: it reads the Claude Code
// hook JSON from stdin and forwards a distilled event to the daemon's inbox.
// It must never break the agent: any error just means no inbox entry.
func runHook(eventName, agent string) {
	// App-launched runs already stream their events to the orchestrator; skip
	// the hook so they don't also show up as a separate "Local" session.
	if os.Getenv("ANYWHERE_APP_RUN") != "" {
		return
	}
	if agent == "" {
		agent = "claude-code"
	}
	hev, _ := hooks.ParsePayload(os.Stdin)
	if eventName == "" {
		eventName = hev.EventName
	}

	ev := inbox.Event{
		Agent:     agent,
		Type:      eventName,
		SessionID: hev.SessionID,
		Cwd:       hev.Cwd,
		Tool:      hev.ToolName,
		Summary:   hookSummary(eventName, hev),
		TmuxPane:  os.Getenv("TMUX_PANE"),
	}
	// Hooks carry no assistant text; on turn end, read the transcript so the
	// app can show what the model actually replied.
	if eventName == "Stop" || eventName == "SubagentStop" {
		txt := hev.LastAssistant // codex provides this inline
		if txt == "" {
			// ALL assistant text since the last real user prompt — not just the
			// final message — so the app shows everything the model said this turn.
			txt, _ = assistantTurnText(hev.TranscriptPath)
			if txt == "" {
				txt, _ = hooks.LastAssistantText(hev.TranscriptPath) // fallback
			}
		}
		if txt != "" {
			ev.Text = txt
			ev.Summary = truncate(txt, 100)
		}
	}
	// AskUserQuestion is Claude Code's multiple-choice prompt. Surface its
	// question + option labels as a human_input_required event so the app renders
	// answer buttons; the pick is applied by navigating the live tmux menu.
	if eventName == "PreToolUse" && hev.ToolName == "AskUserQuestion" {
		if q, opts := askUserQuestion(hev.ToolInput); len(opts) > 0 {
			ev.Type = "human_input_required"
			ev.Summary = q
			ev.Options = opts
		}
	}
	body, _ := json.Marshal(ev)
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Post(hookURL(), "application/json", bytes.NewReader(body))
	if err == nil {
		resp.Body.Close()
	}
	// Always succeed so we never block the agent.
}

// assistantTurnText reads a Claude Code JSONL transcript and returns ALL of the
// assistant's text for the latest turn — every text block across every assistant
// message since the last real user prompt (tool_result-only user lines don't
// count), joined in order. This is what makes the app show the model's full
// running commentary, not just its final sentence.
func assistantTurnText(transcriptPath string) (string, error) {
	if transcriptPath == "" {
		return "", nil
	}
	data, err := os.ReadFile(transcriptPath)
	if err != nil {
		return "", err
	}
	lines := strings.Split(string(data), "\n")
	// Walk back to the line after the last genuine user prompt.
	start := 0
	for i := len(lines) - 1; i >= 0; i-- {
		var rec map[string]any
		if json.Unmarshal([]byte(strings.TrimSpace(lines[i])), &rec) != nil {
			continue
		}
		if rec["type"] != "user" {
			continue
		}
		msg, _ := rec["message"].(map[string]any)
		if isRealUserPrompt(msg) {
			start = i + 1
			break
		}
	}
	var parts []string
	for i := start; i < len(lines); i++ {
		var rec map[string]any
		if json.Unmarshal([]byte(strings.TrimSpace(lines[i])), &rec) != nil {
			continue
		}
		msg, ok := rec["message"].(map[string]any)
		if !ok || (rec["type"] != "assistant" && msg["role"] != "assistant") {
			continue
		}
		if t := textBlocks(msg); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

// isRealUserPrompt is true for a user line the human actually typed (has a text
// block or a plain-string content), false for tool_result-only carrier lines.
func isRealUserPrompt(msg map[string]any) bool {
	if msg == nil {
		return false
	}
	switch c := msg["content"].(type) {
	case string:
		return strings.TrimSpace(c) != ""
	case []any:
		for _, item := range c {
			if b, ok := item.(map[string]any); ok && b["type"] == "text" {
				return true
			}
		}
	}
	return false
}

// textBlocks concatenates the "text" blocks of one assistant message.
func textBlocks(msg map[string]any) string {
	content, ok := msg["content"].([]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, item := range content {
		block, ok := item.(map[string]any)
		if !ok || block["type"] != "text" {
			continue
		}
		if t, ok := block["text"].(string); ok {
			b.WriteString(t)
		}
	}
	return b.String()
}

// askUserQuestion pulls the first question and its option labels out of an
// AskUserQuestion tool_input. Shape: {questions:[{question, header,
// options:[{label, description}]}]}. Returns ("", nil) when it can't parse one.
func askUserQuestion(ti map[string]any) (string, []string) {
	qs, ok := ti["questions"].([]any)
	if !ok || len(qs) == 0 {
		return "", nil
	}
	first, ok := qs[0].(map[string]any)
	if !ok {
		return "", nil
	}
	question, _ := first["question"].(string)
	if question == "" {
		question, _ = first["header"].(string)
	}
	rawOpts, _ := first["options"].([]any)
	var labels []string
	for _, o := range rawOpts {
		m, ok := o.(map[string]any)
		if !ok {
			continue
		}
		if l, _ := m["label"].(string); l != "" {
			labels = append(labels, l)
		}
	}
	if question == "" {
		question = "Choose an option"
	}
	return question, labels
}

func hookSummary(event string, ev hooks.HookEvent) string {
	switch event {
	case "Notification":
		if m, _ := ev.Raw["message"].(string); m != "" {
			return m
		}
		return "needs your attention"
	case "PreToolUse":
		if ev.Command != "" {
			return "→ " + ev.ToolName + ": " + truncate(ev.Command, 80)
		}
		return "→ " + ev.ToolName
	case "PostToolUse":
		return "✓ " + ev.ToolName
	case "Stop", "SubagentStop":
		return "turn complete"
	case "UserPromptSubmit":
		if pr, _ := ev.Raw["prompt"].(string); pr != "" {
			return "you: " + truncate(pr, 80)
		}
		return "prompt submitted"
	default:
		return event
	}
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// installHooks merges anywhere's hooks into ~/.claude/settings.json so any
// Claude Code run on this machine reports to the inbox. Existing settings and
// other hooks are preserved.
func installHooks() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	path := filepath.Join(home, ".claude", "settings.json")

	settings := map[string]any{}
	if data, rerr := os.ReadFile(path); rerr == nil {
		_ = json.Unmarshal(data, &settings)
	}

	hooks, _ := settings["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}

	events := []struct {
		name    string
		matched bool // tool events use a matcher
	}{
		{"PreToolUse", true}, {"PostToolUse", true},
		{"Notification", false}, {"Stop", false}, {"UserPromptSubmit", false},
	}
	for _, e := range events {
		cmd := fmt.Sprintf("%s hook %s", exe, e.name)
		entry := map[string]any{
			"hooks": []any{map[string]any{"type": "command", "command": cmd}},
		}
		if e.matched {
			entry["matcher"] = "*"
		}
		// Remove any prior anywhere handlers (regardless of binary path) so we
		// never accumulate duplicates across upgrades/path changes.
		arr := stripAnywhereHooks(hooks[e.name])
		hooks[e.name] = append(arr, entry)
	}
	settings["hooks"] = hooks

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	out, _ := json.MarshalIndent(settings, "", "  ")
	if err := os.WriteFile(path, out, 0o644); err != nil {
		return err
	}
	fmt.Printf("installed anywhere hooks into %s\n", path)

	// Best-effort: also wire up Codex (separate hook system). Don't fail the
	// whole command if Codex isn't installed.
	if err := installCodexHooks(exe); err != nil {
		fmt.Printf("codex hooks: %v (skipped)\n", err)
	}
	return nil
}

// installCodexHooks writes ~/.codex/hooks.json (Claude-style lifecycle hooks)
// and enables the `hooks` feature in ~/.codex/config.toml so Codex sessions
// also report to the unified inbox. Codex passes a Claude-style payload, so the
// same `anywhered hook <Event> codex` handler works.
func installCodexHooks(exe string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	codexDir := filepath.Join(home, ".codex")
	if _, err := os.Stat(codexDir); err != nil {
		return fmt.Errorf("no ~/.codex")
	}

	group := func(event string) []any {
		cmd := fmt.Sprintf("%s hook %s codex", exe, event)
		return []any{map[string]any{
			"hooks": []any{map[string]any{"type": "command", "command": cmd}},
		}}
	}
	// Codex 0.141 keys hooks by the PascalCase event name (PreToolUse, …) — the
	// same identifiers Claude Code uses. Earlier snake_case keys (pre_tool_use)
	// were silently ignored, so terminal Codex sessions never reached the inbox.
	hooksJSON := map[string]any{
		"hooks": map[string]any{
			"SessionStart":     group("SessionStart"),
			"UserPromptSubmit": group("UserPromptSubmit"),
			"PreToolUse":       group("PreToolUse"),
			"PostToolUse":      group("PostToolUse"),
			"Stop":             group("Stop"),
		},
	}
	hp := filepath.Join(codexDir, "hooks.json")
	out, _ := json.MarshalIndent(hooksJSON, "", "  ")
	if err := os.WriteFile(hp, out, 0o644); err != nil {
		return err
	}

	// Enable the feature in config.toml (append [features] hooks = true if absent).
	cfg := filepath.Join(codexDir, "config.toml")
	data, _ := os.ReadFile(cfg)
	text := string(data)
	if !strings.Contains(text, "hooks = true") {
		if strings.Contains(text, "[features]") {
			// Insert `hooks = true` right under the existing [features] table.
			text = strings.Replace(text, "[features]", "[features]\nhooks = true", 1)
		} else {
			text += "\n[features]\nhooks = true\n"
		}
		if werr := os.WriteFile(cfg, []byte(text), 0o644); werr != nil {
			return werr
		}
	}
	fmt.Printf("installed codex hooks into %s (enable trust: codex will prompt, or run with --dangerously-bypass-hook-trust)\n", hp)
	return nil
}

// stripAnywhereHooks returns the matcher groups for an event with every
// anywhere-owned command handler removed (any binary path), dropping groups
// that become empty.
func stripAnywhereHooks(v any) []any {
	arr, _ := v.([]any)
	out := make([]any, 0, len(arr))
	for _, g := range arr {
		gm, _ := g.(map[string]any)
		hs, _ := gm["hooks"].([]any)
		kept := make([]any, 0, len(hs))
		for _, h := range hs {
			hm, _ := h.(map[string]any)
			if c, _ := hm["command"].(string); strings.Contains(c, "anywhered hook ") {
				continue
			}
			kept = append(kept, h)
		}
		if len(kept) > 0 {
			gm["hooks"] = kept
			out = append(out, gm)
		}
	}
	return out
}
