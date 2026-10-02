package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/liliang-cn/anywhered/internal/inbox"
)

func cwdFeed(cwds ...string) []inbox.Event {
	out := make([]inbox.Event, 0, len(cwds))
	base := time.Date(2026, 7, 29, 18, 0, 0, 0, time.UTC)
	for i, cwd := range cwds {
		out = append(out, inbox.Event{Cwd: cwd, OccurredAt: base.Add(time.Duration(i) * time.Minute)})
	}
	return out
}

func TestRepoPathResolvesAKnownProject(t *testing.T) {
	dir := t.TempDir()
	got, ok := repoPath(cwdFeed("/nope/other", dir), filepath.Base(dir))
	if !ok || got != dir {
		t.Fatalf("repoPath = (%q, %v), want (%q, true)", got, ok, dir)
	}
}

func TestRepoPathPrefersWhereTheProjectIsNow(t *testing.T) {
	// A repo reopened elsewhere: the newest sighting wins, so work does not
	// start in a stale copy.
	old := t.TempDir()
	now := filepath.Join(t.TempDir(), filepath.Base(old))
	if err := os.MkdirAll(now, 0o755); err != nil {
		t.Fatal(err)
	}
	got, ok := repoPath(cwdFeed(old, now), filepath.Base(old))
	if !ok || got != now {
		t.Fatalf("repoPath = (%q, %v), want the newest sighting %q", got, ok, now)
	}
}

func TestRepoPathRejectsUnknownNames(t *testing.T) {
	// A name nobody has run an agent in cannot start one: chat must not be able
	// to go looking around the filesystem.
	if got, ok := repoPath(cwdFeed("/tmp/known"), "somewhere-else"); ok {
		t.Fatalf("repoPath = %q, want no match", got)
	}
	if _, ok := repoPath(cwdFeed(), ""); ok {
		t.Fatal("an empty selector must not resolve to anything")
	}
}

func TestRepoPathAcceptsAnAbsolutePathThatExists(t *testing.T) {
	dir := t.TempDir()
	if got, ok := repoPath(nil, dir); !ok || got != dir {
		t.Fatalf("repoPath = (%q, %v), want (%q, true)", got, ok, dir)
	}
	if _, ok := repoPath(nil, "/definitely/not/here"); ok {
		t.Fatal("a path that does not exist must not resolve")
	}
}

func TestAgentCommandLineQuotesTheTask(t *testing.T) {
	// The task comes from a chat message, so it must reach the agent as one
	// argument and never as shell syntax.
	got := agentCommandLine(agents["claude"], "rm -rf / ; echo 'pwned'", false)
	want := `claude --permission-mode bypassPermissions 'rm -rf / ; echo '\''pwned'\'''`
	if got != want {
		t.Fatalf("agentCommandLine = %s\nwant %s", got, want)
	}
}

func TestAgentCommandLineRunsUnattended(t *testing.T) {
	// Nobody is at the keyboard to answer a permission prompt, so an agent
	// started from chat has to be allowed to act or it stalls at the first write.
	// The trust prompts count as permission prompts here: codex refuses outside
	// a git repository and gemini refuses in a directory nobody has trusted, and
	// both refuse before doing any work.
	if got := agentCommandLine(agents["claude"], "", false); got != "claude --permission-mode bypassPermissions" {
		t.Fatalf("agentCommandLine = %q", got)
	}
	if got := agentCommandLine(agents["codex"], "", false); got != "codex --dangerously-bypass-approvals-and-sandbox --skip-git-repo-check" {
		t.Fatalf("agentCommandLine = %q", got)
	}
	if got := agentCommandLine(agents["gemini"], "", false); got != "gemini --skip-trust" {
		t.Fatalf("agentCommandLine = %q", got)
	}
}

func TestAgentCommandLineCanResume(t *testing.T) {
	if got := agentCommandLine(agents["claude"], "接着做", true); got != "claude --permission-mode bypassPermissions -c '接着做'" {
		t.Fatalf("agentCommandLine = %q", got)
	}
	// codex has no equivalent here; asking to resume must not invent a flag.
	if got := agentCommandLine(agents["codex"], "", true); got != "codex --dangerously-bypass-approvals-and-sandbox --skip-git-repo-check" {
		t.Fatalf("agentCommandLine = %q", got)
	}
}

func TestAgentCommandLineFlattensNewlines(t *testing.T) {
	// The line is typed into a shell, so an embedded newline would submit half
	// a command.
	got := agentCommandLine(agents["claude"], "do this\nthen that", false)
	if strings.Contains(got, "\n") {
		t.Fatalf("agentCommandLine = %q, must be one line", got)
	}
	if got != `claude --permission-mode bypassPermissions 'do this then that'` {
		t.Fatalf("agentCommandLine = %s", got)
	}
}

func TestAgentCommandLineWithoutATask(t *testing.T) {
	// No task means no quoted argument — but the autonomy flags stay, because
	// they are about being able to work at all, not about what the work is.
	if got := agentCommandLine(agents["gemini"], "   ", false); got != "gemini --skip-trust" {
		t.Fatalf("agentCommandLine = %q, want gemini with no task argument", got)
	}
}
