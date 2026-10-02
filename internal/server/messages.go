package server

import (
	"github.com/liliang-cn/anywhered/internal/events"
	"github.com/liliang-cn/anywhered/internal/files"
	"github.com/liliang-cn/anywhered/internal/inbox"
	"github.com/liliang-cn/anywhered/internal/orchestrator"
	"github.com/liliang-cn/anywhered/internal/termsession"
	"github.com/liliang-cn/anywhered/internal/tmux"
	"github.com/liliang-cn/anywhered/internal/usage"
)

// clientMsg is a control-channel message from the client.
type clientMsg struct {
	Type string `json:"type"`
	// agent runs
	ID              string         `json:"id,omitempty"`
	Provider        string         `json:"provider,omitempty"`
	Prompt          string         `json:"prompt,omitempty"`
	Cwd             string         `json:"cwd,omitempty"`
	Continue        bool           `json:"continue,omitempty"`          // create_run: claude -c (continue last in cwd)
	ResumeSessionID string         `json:"resume_session_id,omitempty"` // create_run: adopt a session by id
	RunID           string         `json:"run_id,omitempty"`
	PrevRunID       string         `json:"prev_run_id,omitempty"` // resume_run: which run to continue
	Since           int64          `json:"since,omitempty"`
	CheckpointID    string         `json:"checkpoint_id,omitempty"`
	Response        map[string]any `json:"response,omitempty"`
	// terminal sessions
	Cmd      string `json:"cmd,omitempty"`
	Rows     int    `json:"rows,omitempty"`
	Cols     int    `json:"cols,omitempty"`
	TmuxName string `json:"tmux_name,omitempty"` // term_create / tmux window ops: session name
	Window   int    `json:"window,omitempty"`    // tmux_select_window / tmux_kill_window: window index
	// file browse/transfer
	Path       string `json:"path,omitempty"`
	Content    string `json:"content,omitempty"`     // file_write: utf-8 text
	ContentB64 string `json:"content_b64,omitempty"` // file_write: base64 bytes
	// local (hook-reported) session control via tmux
	SessionID   string `json:"session_id,omitempty"`
	Key         string `json:"key,omitempty"`          // named key for local_key (Enter, Escape, C-c, …)
	OptionIndex int    `json:"option_index,omitempty"` // local_choose: 0-based menu option
	// push
	DeviceToken string `json:"device_token,omitempty"` // register_push
}

// serverMsg is a control-channel reply/push to the client.
type serverMsg struct {
	Type        string                 `json:"type"`
	ID          string                 `json:"id,omitempty"`
	Items       []orchestrator.RunInfo `json:"items,omitempty"`
	TermItems   []termsession.Info     `json:"term_items,omitempty"`
	TmuxItems   []tmux.Session         `json:"tmux_items,omitempty"`
	TmuxWindows []tmux.Window          `json:"tmux_windows,omitempty"` // windows of a session (tabs)
	Session     string                 `json:"session,omitempty"`      // session the windows belong to
	// Via says how a local_send actually reached the agent: typed into its tmux
	// pane or terminal tab (it has the instruction now), or queued for its Stop
	// hook (it sees it when the current turn ends). The difference is what the
	// person waiting is really asking about.
	Via        string        `json:"via,omitempty"`
	Event      *events.Event `json:"event,omitempty"`
	InboxItems []inbox.Event `json:"inbox_items,omitempty"`
	InboxEvent *inbox.Event  `json:"inbox_event,omitempty"`
	Error      string        `json:"error,omitempty"`
	// file browse/transfer
	Path       string        `json:"path,omitempty"`        // resolved absolute path
	Files      []files.Entry `json:"files,omitempty"`       // file_list result
	ContentB64 string        `json:"content_b64,omitempty"` // file_read result
	Truncated  bool          `json:"truncated,omitempty"`
	Bytes      int           `json:"bytes,omitempty"`
	Status     string        `json:"status,omitempty"` // git_diff: porcelain status
	Diff       string        `json:"diff,omitempty"`   // git_diff: unified diff
	// account usage (5-hour + weekly rate-limit utilization), per agent
	Usage *usage.Combined `json:"usage,omitempty"`
}
