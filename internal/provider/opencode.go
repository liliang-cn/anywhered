package provider

import (
	"context"
	"fmt"
	"slices"
	"sort"

	"github.com/liliang-cn/agentcli/cliagent"
	"github.com/liliang-cn/anywhered/internal/config"
)

var opencodeModes = []string{"headless-code", "terminal-task"}

type opencodeFactory struct {
	binary string
	envCfg map[string]string
}

func NewOpenCode(c config.ProviderConfig) cliagent.Provider {
	bin := c.Binary
	if bin == "" {
		bin = "opencode"
	}
	return opencodeFactory{binary: bin, envCfg: c.Env}
}

func (opencodeFactory) Name() string { return "opencode-beta" }

func (opencodeFactory) Capabilities() cliagent.Capabilities {
	return cliagent.Capabilities{SupportsPTY: true, RequiresWorkspace: true}
}

func (f opencodeFactory) NewSession() cliagent.Session {
	return &opencodeSession{binary: f.binary, envCfg: f.envCfg, lb: &cliagent.LineBuffer{}}
}

type opencodeSession struct {
	binary string
	envCfg map[string]string
	lb     *cliagent.LineBuffer
}

func (s *opencodeSession) BuildCommand(ctx context.Context, req cliagent.Request) (cliagent.CommandSpec, error) {
	if !slices.Contains(opencodeModes, req.Mode) {
		return cliagent.CommandSpec{}, fmt.Errorf("%w: %s", cliagent.ErrUnsupportedMode, req.Mode)
	}
	argv := []string{s.binary, "run", req.Prompt}
	return cliagent.CommandSpec{Argv: argv, Env: mergeEnv(s.envCfg, req.Env), WorkDir: req.WorkspacePath}, nil
}

func (s *opencodeSession) ParseChunk(chunk []byte) ([]cliagent.Event, error) {
	return linesToTerminalOutput(s.lb.Feed(chunk)), nil
}

func (s *opencodeSession) Finalize(ctx context.Context, full []byte, exitCode int) (cliagent.Result, []cliagent.Event, error) {
	return cliagent.Result{ExitCode: exitCode}, linesToTerminalOutput(s.lb.Flush()), nil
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
