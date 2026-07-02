package events

// Canonical event type names (subset relevant to MVP). See DESIGN.md §17.2.
const (
	TypeRunQueued    = "run.queued"
	TypeRunStarted   = "run.started"
	TypeRunCompleted = "run.completed"
	TypeRunFailed    = "run.failed"
	TypeRunCancelled = "run.cancelled"

	TypeSandboxCreating = "sandbox.creating"
	TypeSandboxReady    = "sandbox.ready"
	TypeSandboxFailed   = "sandbox.failed"

	TypeUserPrompt = "user.prompt" // a follow-up message the user sent into the run

	TypeAgentMessage    = "agent.message"
	TypeAgentToolCall   = "agent.tool_call"
	TypeAgentToolResult = "agent.tool_result"
	TypeAgentError      = "agent.error"

	TypeTerminalOutput = "terminal.output"
	TypeTerminalExit   = "terminal.exit"

	TypeArtifactCreated = "artifact.created"

	// TypeProviderRateLimit carries the provider's distilled rate-limit gate
	// signal (Claude Code's `rate_limit_event`). Payload: {status, resets_at,
	// rate_limit_type, overage_status, is_using_overage}. The worker upserts a
	// per-provider snapshot from it for the admin status view.
	TypeProviderRateLimit = "provider.rate_limit"

	// TypeHumanInputRequired is emitted when the agent enters the
	// aas.human.await tool. Payload: {checkpoint_id, stage, summary,
	// options[]}. UI is expected to render a card and POST a response
	// to /runs/:id/respond.
	TypeHumanInputRequired = "human_input_required"
	// TypeHumanInputReceived is emitted right after /respond delivers
	// the operator's answer, so the event stream shows what was decided.
	// Payload: {checkpoint_id, stage, response}.
	TypeHumanInputReceived = "human_input_received"
)
