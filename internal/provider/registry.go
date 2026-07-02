package provider

import (
	"github.com/liliang-cn/agentcli/cliagent"
	"github.com/liliang-cn/anywhered/internal/config"
)

var (
	claudeModes = []string{"headless-code", "terminal-task", "browser-task", "desktop-task", "computer-task"}
	agentModes  = []string{"headless-code", "terminal-task"}
)

func LoadFromConfig(cfg map[string]config.ProviderConfig) *cliagent.Registry {
	reg := cliagent.NewRegistry()
	for name, pc := range cfg {
		if !pc.Enabled {
			continue
		}
		switch name {
		case "claude-code":
			reg.Register(cliagent.NewClaude(claudeOpts(pc)...))
		case "codex":
			reg.Register(cliagent.NewCodex(agentOpts("codex", pc)...))
		case "gemini-cli":
			reg.Register(cliagent.NewGemini(agentOpts("gemini-cli", pc)...))
		case "opencode-beta":
			reg.Register(NewOpenCode(pc))
		case "echo":
			reg.Register(NewEcho())
		}
	}
	return reg
}

func claudeOpts(pc config.ProviderConfig) []cliagent.Option {
	base := map[string]string{"MCP_TOOL_TIMEOUT": "1800000"}
	for k, v := range pc.Env {
		base[k] = v
	}
	opts := []cliagent.Option{
		cliagent.WithName("claude-code"),
		cliagent.WithBaseEnv(base),
		cliagent.WithModelEnv("CLAUDE_MODEL"),
		cliagent.WithMCPConfig(".aas-mcp.json", true),
		cliagent.WithAllowedModes(claudeModes),
	}
	if pc.Binary != "" {
		opts = append(opts, cliagent.WithBinary(pc.Binary))
	}
	return opts
}

func agentOpts(name string, pc config.ProviderConfig) []cliagent.Option {
	opts := []cliagent.Option{
		cliagent.WithName(name),
		cliagent.WithBaseEnv(pc.Env),
		cliagent.WithAllowedModes(agentModes),
	}
	if pc.Binary != "" {
		opts = append(opts, cliagent.WithBinary(pc.Binary))
	}
	return opts
}
