package provider

import (
	"context"
	"fmt"
	"slices"
	"sort"

	"github.com/liliang-cn/agentexec"
	"github.com/liliang-cn/anywhered/internal/config"
)

var opencodeModes = []string{"headless-code", "terminal-task"}

type opencodeFactory struct {
	binary string
	envCfg map[string]string
}

func NewOpenCode(c config.ProviderConfig) agentexec.Provider {
	bin := c.Binary
	if bin == "" {
		bin = "opencode"
	}
	return opencodeFactory{binary: bin, envCfg: c.Env}
}

func (opencodeFactory) Name() string { return "opencode-beta" }

func (opencodeFactory) Capabilities() agentexec.Capabilities {
	return agentexec.Capabilities{SupportsPTY: true, RequiresWorkspace: true}
}

func (f opencodeFactory) NewSession() agentexec.Session {
	return &opencodeSession{binary: f.binary, envCfg: f.envCfg, lb: &agentexec.LineBuffer{}}
}

type opencodeSession struct {
	binary string
	envCfg map[string]string
	lb     *agentexec.LineBuffer
}

func (s *opencodeSession) BuildCommand(ctx context.Context, req agentexec.Request) (agentexec.CommandSpec, error) {
	if !slices.Contains(opencodeModes, req.Mode) {
		return agentexec.CommandSpec{}, fmt.Errorf("%w: %s", agentexec.ErrUnsupportedMode, req.Mode)
	}
	argv := []string{s.binary, "run", req.Prompt}
	return agentexec.CommandSpec{Argv: argv, Env: mergeEnv(s.envCfg, req.Env), WorkDir: req.WorkspacePath}, nil
}

func (s *opencodeSession) ParseChunk(chunk []byte) ([]agentexec.Event, error) {
	return linesToTerminalOutput(s.lb.Feed(chunk)), nil
}

func (s *opencodeSession) Finalize(ctx context.Context, full []byte, exitCode int) (agentexec.Result, []agentexec.Event, error) {
	return agentexec.Result{ExitCode: exitCode}, linesToTerminalOutput(s.lb.Flush()), nil
}

func (*opencodeSession) SessionID() string { return "" }

func mergeEnv(base, over map[string]string) []string {
	merged := make(map[string]string, len(base)+len(over))
	for k, v := range base {
		if v != "" {
			merged[k] = v
		}
	}
	for k, v := range over {
		merged[k] = v
	}
	out := make([]string, 0, len(merged))
	for k, v := range merged {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}
