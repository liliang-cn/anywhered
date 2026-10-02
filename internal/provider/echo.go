package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/liliang-cn/agentexec"
)

type echoFactory struct{}

func NewEcho() agentexec.Provider { return echoFactory{} }

func (echoFactory) Name() string { return "echo" }

func (echoFactory) Capabilities() agentexec.Capabilities {
	return agentexec.Capabilities{SupportsPTY: true}
}

func (echoFactory) NewSession() agentexec.Session { return &echoSession{lb: &agentexec.LineBuffer{}} }

type echoSession struct {
	lb *agentexec.LineBuffer
}

func (*echoSession) BuildCommand(ctx context.Context, req agentexec.Request) (agentexec.CommandSpec, error) {
	script := fmt.Sprintf(
		"echo 'agent: running echo provider for run %s'; "+
			"echo 'agent: prompt was:'; "+
			"printf '%%s\\n' %s; "+
			"echo 'agent: --- environment probe ---'; "+
			"id || true; "+
			"uname -a || true; "+
			"echo 'pwd:' $(pwd); "+
			"echo 'mounts:' $(awk '$5 ~ /^\\/(workspace|aas|tmp)/ {print $5}' /proc/self/mountinfo 2>/dev/null | sort -u | tr '\\n' ' '); "+
			"sleep 6; "+
			"echo 'agent: done'",
		shellQuote(req.RunID),
		shellQuote(req.Prompt),
	)
	return agentexec.CommandSpec{
		Argv:    []string{"/bin/sh", "-c", script},
		WorkDir: req.WorkspacePath,
	}, nil
}

func (s *echoSession) ParseChunk(chunk []byte) ([]agentexec.Event, error) {
	return linesToTerminalOutput(s.lb.Feed(chunk)), nil
}

func (s *echoSession) Finalize(ctx context.Context, full []byte, exitCode int) (agentexec.Result, []agentexec.Event, error) {
	return agentexec.Result{ExitCode: exitCode, Summary: "echo completed"}, linesToTerminalOutput(s.lb.Flush()), nil
}

func (*echoSession) SessionID() string { return "" }

func linesToTerminalOutput(lines []string) []agentexec.Event {
	if len(lines) == 0 {
		return nil
	}
	out := make([]agentexec.Event, 0, len(lines))
	for _, line := range lines {
		out = append(out, agentexec.Event{
			Type:    agentexec.EventTerminalOutput,
			Payload: map[string]any{"line": line},
		})
	}
	return out
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
