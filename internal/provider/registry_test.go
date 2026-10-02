package provider

import (
	"slices"
	"testing"

	"github.com/liliang-cn/agentexec"
)

// Claude and Gemini keep the names this daemon has always used, or every
// stored run under the old name stops resolving; the rest are registered under
// the names agentexec discovered them by.
func TestDiscoveredKeepsTheNamesRunsWereStoredUnder(t *testing.T) {
	reg := Discovered([]agentexec.Installed{
		{Name: "claude", Binary: "/bin/true"},
		{Name: "gemini", Binary: "/bin/true"},
		{Name: "kimi", Binary: "/bin/true"},
		{Name: "opencode", Binary: "/bin/true"},
	})
	got := reg.Names()
	for _, want := range []string{"claude-code", "gemini-cli", "kimi", "opencode", "echo"} {
		if !slices.Contains(got, want) {
			t.Errorf("missing %q in %v", want, got)
		}
	}
	for _, stale := range []string{"claude", "gemini"} {
		if slices.Contains(got, stale) {
			t.Errorf("%q registered under its discovered name too: %v", stale, got)
		}
	}
}

// Every agent must accept the mode the orchestrator runs it in, or a headless
// run of it fails before it starts.
func TestDiscoveredAgentsAcceptTheHeadlessMode(t *testing.T) {
	reg := Discovered([]agentexec.Installed{{Name: "kimi", Binary: "/bin/true"}})
	p, err := reg.Get("kimi")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.NewSession().BuildCommand(t.Context(), agentexec.Request{Mode: "headless-code", Prompt: "x", WorkspacePath: t.TempDir()}); err != nil {
		t.Fatalf("headless-code refused: %v", err)
	}
}
