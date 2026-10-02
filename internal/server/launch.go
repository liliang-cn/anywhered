package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/liliang-cn/anywhered/internal/inbox"
	"github.com/liliang-cn/anywhered/internal/iterm"
)

// Starting an agent is the one operation here that creates something rather
// than talking to something that already exists, so it is the one that most
// needs its inputs pinned down. Two rules do most of that work: the command is
// chosen from a fixed table rather than taken from the request, and the working
// directory must be a real directory — by default one this machine has already
// seen an agent run in.

// agentSpec is how to start one kind of agent.
type agentSpec struct {
	bin string
	// autonomy is what lets it work with nobody at the keyboard. An agent
	// started from a chat message has no one to answer its permission prompt, so
	// without this it stops at the first file it wants to write and looks hung.
	//
	// The trust prompts belong here for the same reason, and they are easy to
	// miss because they are not permission prompts and not in `--help`: codex
	// refuses outside a git repository ("Not inside a trusted directory and
	// --skip-git-repo-check was not specified") and gemini refuses in any
	// directory a person has not trusted interactively — measured 2026-09-02,
	// including inside a brand-new git repo. Both refuse before doing any work,
	// and nobody sent from a chat message is there to answer either.
	autonomy []string
	// resume continues the last session in that directory instead of starting
	// cold, so an agent restarted after a crash keeps its context.
	resume string
}

// agents maps the name a person would say to how to start it. A request cannot
// name anything outside this table: the text arriving here came from a chat
// message, and a chat message must not be able to run a command.
var agents = map[string]agentSpec{
	"claude":      {bin: "claude", autonomy: []string{"--permission-mode", "bypassPermissions"}, resume: "-c"},
	"claude-code": {bin: "claude", autonomy: []string{"--permission-mode", "bypassPermissions"}, resume: "-c"},
	"codex":       {bin: "codex", autonomy: []string{"--dangerously-bypass-approvals-and-sandbox", "--skip-git-repo-check"}},
	"gemini":      {bin: "gemini", autonomy: []string{"--skip-trust"}},
}

// launchRequest is POST /api/launch.
type launchRequest struct {
	Project  string `json:"project"`  // a project name already seen, or an absolute path
	Task     string `json:"task"`     // optional first instruction
	Agent    string `json:"agent"`    // optional; defaults to claude
	Continue bool   `json:"continue"` // resume the last session in that directory
	// Headless runs the agent without a terminal tab, as a daemon run. Implied
	// for any agent that has no terminal recipe here.
	Headless bool `json:"headless"`
}

// handleLaunch opens a terminal tab and starts an agent in it.
func (s *Server) handleLaunch(w http.ResponseWriter, r *http.Request) {
	if !s.authed(w, r) {
		return
	}
	var body launchRequest
	if json.NewDecoder(r.Body).Decode(&body) != nil {
		http.Error(w, "invalid body", http.StatusBadRequest)
		return
	}
	reply := func(status int, payload map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(payload)
	}

	want := strings.ToLower(strings.TrimSpace(body.Agent))
	if want == "" {
		want = "claude"
	}
	dir, found := repoPath(s.inbox.Recent(recentWindow), body.Project)
	if !found {
		reply(http.StatusBadRequest, map[string]any{"ok": false,
			"reason": fmt.Sprintf("no directory matches %q — give an absolute path, or a project an agent has run in before", body.Project)})
		return
	}
	spec, ok := agents[want]
	if !ok || body.Headless {
		// No terminal recipe for it, or none wanted: the daemon runs it
		// itself, and its replies come back as notifications rather than
		// through a tab someone can look at.
		out, err := s.startHeadless(want, dir, body.Task, body.Continue)
		if err != nil {
			reply(http.StatusBadRequest, map[string]any{"ok": false, "reason": err.Error()})
			return
		}
		out["project"] = filepath.Base(strings.TrimRight(dir, "/"))
		reply(http.StatusOK, out)
		return
	}

	line := agentCommandLine(spec, body.Task, body.Continue)
	tty, err := iterm.Open(r.Context(), dir, line)
	if err != nil {
		reply(http.StatusOK, map[string]any{"ok": false, "reason": err.Error()})
		return
	}
	reply(http.StatusOK, map[string]any{
		"ok": true, "cwd": dir, "tty": tty, "agent": spec.bin, "command": line,
		"project": filepath.Base(strings.TrimRight(dir, "/")),
	})
}

// agentCommandLine builds the shell line that starts the agent.
//
// The task becomes the agent's first prompt, quoted as one argument. Its
// newlines are collapsed first: the line is submitted to a shell by typing it,
// so an embedded newline would submit half a command.
func agentCommandLine(spec agentSpec, task string, resume bool) string {
	parts := append([]string{spec.bin}, spec.autonomy...)
	if resume && spec.resume != "" {
		parts = append(parts, spec.resume)
	}
	if task = strings.Join(strings.Fields(task), " "); task != "" {
		parts = append(parts, iterm.ShellQuote(task))
	}
	return strings.Join(parts, " ")
}

// repoPath resolves what a person called a project into a directory.
//
// An absolute path is taken at its word; anything else is matched against the
// directories agents have actually run in, newest first. That restriction is
// deliberate — it means a chat message can start work in a repo the machine
// already knows, and cannot go wandering the filesystem for a name that happens
// to match.
func repoPath(events []inbox.Event, selector string) (string, bool) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return "", false
	}
	if strings.HasPrefix(selector, "/") || strings.HasPrefix(selector, "~") {
		dir := expandHome(selector)
		if isDir(dir) {
			return dir, true
		}
		return "", false
	}
	// Newest first, so a project reopened elsewhere resolves to where it is now.
	var exact, prefix string
	lower := strings.ToLower(selector)
	for i := len(events) - 1; i >= 0; i-- {
		cwd := strings.TrimRight(events[i].Cwd, "/")
		if cwd == "" {
			continue
		}
		base := strings.ToLower(filepath.Base(cwd))
		switch {
		case base == lower && exact == "":
			exact = cwd
		case strings.HasPrefix(base, lower) && prefix == "":
			prefix = cwd
		}
		if exact != "" {
			break
		}
	}
	for _, dir := range []string{exact, prefix} {
		if dir != "" && isDir(dir) {
			return dir, true
		}
	}
	return "", false
}

func expandHome(path string) string {
	if !strings.HasPrefix(path, "~") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	return filepath.Join(home, strings.TrimPrefix(path, "~"))
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
