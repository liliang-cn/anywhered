package provider

import (
	"github.com/liliang-cn/agentexec"
	"github.com/liliang-cn/anywhered/internal/config"
)

var (
	claudeModes = []string{"headless-code", "terminal-task", "browser-task", "desktop-task", "computer-task"}
	agentModes  = []string{"headless-code", "terminal-task"}
)

func LoadFromConfig(cfg map[string]config.ProviderConfig) *agentexec.Registry {
	reg := agentexec.NewRegistry()
	for name, pc := range cfg {
		if !pc.Enabled {
			continue
		}
		switch name {
		case "claude-code":
			reg.Register(agentexec.NewClaude(claudeOpts(pc)...))
		case "codex":
			reg.Register(agentexec.NewCodex(agentOpts("codex", pc)...))
		case "gemini-cli":
			reg.Register(agentexec.NewGemini(agentOpts("gemini-cli", pc)...))
		case "opencode-beta":
			reg.Register(NewOpenCode(pc))
		case "echo":
			reg.Register(NewEcho())
		}
	}
	return reg
}

func claudeOpts(pc config.ProviderConfig) []agentexec.Option {
	base := map[string]string{"MCP_TOOL_TIMEOUT": "1800000"}
	for k, v := range pc.Env {
		base[k] = v
	}
	opts := []agentexec.Option{
		agentexec.WithName("claude-code"),
		agentexec.WithBaseEnv(base),
		agentexec.WithModelEnv("CLAUDE_MODEL"),
		agentexec.WithMCPConfig(".aas-mcp.json", true),
		agentexec.WithAllowedModes(claudeModes),
	}
	if pc.Binary != "" {
		opts = append(opts, agentexec.WithBinary(pc.Binary))
	}
	return opts
}

func agentOpts(name string, pc config.ProviderConfig) []agentexec.Option {
	opts := []agentexec.Option{
		agentexec.WithName(name),
		agentexec.WithBaseEnv(pc.Env),
		agentexec.WithAllowedModes(agentModes),
	}
	if pc.Binary != "" {
		opts = append(opts, agentexec.WithBinary(pc.Binary))
	}
	return opts
}

// legacyNames maps a discovered CLI to the name this daemon has always used for
// it. Runs persisted under ~/.anywhere/runs, the app, and the chat side all say
// "claude-code" and "gemini-cli"; renaming them to what agentexec calls the
// binary would orphan every past run's resume.
var legacyNames = map[string]string{
	"claude": "claude-code",
	"gemini": "gemini-cli",
}

// Discovered registers every agent CLI installed on this machine, plus echo.
//
// The list used to be fixed at claude-code, codex and gemini-cli, so an agent
// the user had installed and configured — kimi, opencode, hermes, pi, copilot,
// goose — could not be started from the phone or the chat at all, even though
// agentexec already knew how to drive and parse every one of them. What is on
// PATH is the honest answer to "what can this machine run"; one that is
// installed but not signed in fails its run with the CLI's own reason, which
// is more useful than being absent from the list.
func Discovered(installed []agentexec.Installed) *agentexec.Registry {
	reg := agentexec.NewRegistry()
	reg.Register(NewEcho())
	for _, inst := range installed {
		pc := config.ProviderConfig{Enabled: true, Binary: inst.Binary}
		switch name := legacyNames[inst.Name]; inst.Name {
		case "claude":
			reg.Register(agentexec.NewClaude(claudeOpts(pc)...))
		case "gemini":
			reg.Register(agentexec.NewGemini(agentOpts(name, pc)...))
		default:
			// agentexec knows the dialect; this daemon only adds what it adds to
			// every non-Claude agent.
			one := agentexec.RegistryFrom([]agentexec.Installed{inst},
				agentexec.WithAllowedModes(agentModes))
			if p, err := one.Get(inst.Name); err == nil {
				reg.Register(p)
			}
		}
	}
	return reg
}
