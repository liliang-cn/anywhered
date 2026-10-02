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
