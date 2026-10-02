// Package openclaw connects anywhered to OpenClaw's chat channels (WeChat,
// Telegram, iMessage, ...) so agent events reach you in a normal chat app and
// you are told what your agents are doing.
//
// OpenClaw exposes every connected channel through its own MCP stdio bridge
// (`openclaw mcp serve`), so that documented surface is used rather than the
// Gateway's internal protocol. Only messages_send is needed: this side pushes
// notifications, while inbound instructions arrive through the MCP tools in
// internal/mcpserver.
//
// The client is a small newline-delimited JSON-RPC 2.0 speaker; pulling in a
// full MCP SDK would outweigh the single call actually needed here.
package openclaw

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Bridge is a running `openclaw mcp serve` process plus its JSON-RPC plumbing.
type Bridge struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser

	mu      sync.Mutex
	nextID  int
	pending map[int]chan rpcResponse
	closed  bool
}

type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

type rpcEnvelope struct {
	ID     *int            `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Start launches the OpenClaw MCP bridge and completes the MCP handshake.
// The caller must Close the bridge to reap the process.
func Start(ctx context.Context, command string, args []string) (*Bridge, error) {
	cmd := exec.CommandContext(ctx, command, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("openclaw stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("openclaw stdout: %w", err)
	}
	// Keep the bridge's stderr. Without it a bridge that dies on startup reports
	// only "closed during initialize", which says nothing about why — and the
	// reason is always on its stderr (a missing plugin, a bad config, a crash).
	// Diagnosing it otherwise means reproducing the launch by hand, in a shell
	// whose environment is not the daemon's.
	var errTail tail
	cmd.Stderr = &errTail

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start openclaw bridge: %w", err)
	}

	b := &Bridge{cmd: cmd, stdin: stdin, pending: make(map[int]chan rpcResponse)}
	go b.readLoop(stdout)

	if err := b.handshake(ctx); err != nil {
		b.Close()
		if msg := errTail.String(); msg != "" {
			return nil, fmt.Errorf("%w; bridge said: %s", err, msg)
		}
		return nil, err
	}
	return b, nil
}

// tail keeps the last few KB written to it, which is where a dying process puts
// the useful part. Safe for concurrent writes: the child writes from its own
// goroutine while Start reads on failure.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

const tailBytes = 4 << 10

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > tailBytes {
		t.buf = t.buf[len(t.buf)-tailBytes:]
	}
	return len(p), nil
}

// String returns the captured output as one line, so it fits a log entry.
func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(strings.Fields(string(t.buf)), " ")
}

// readLoop demultiplexes responses to their waiting callers. Notifications
// (no id) are ignored: this bridge only makes calls.
func (b *Bridge) readLoop(stdout io.Reader) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		var env rpcEnvelope
		if err := json.Unmarshal(scanner.Bytes(), &env); err != nil || env.ID == nil {
			continue
		}
		b.mu.Lock()
		ch, ok := b.pending[*env.ID]
		delete(b.pending, *env.ID)
		b.mu.Unlock()
		if ok {
			ch <- rpcResponse{Result: env.Result, Error: env.Error}
		}
	}
	// Stdout closed: fail every outstanding call instead of hanging.
	b.mu.Lock()
	b.closed = true
	for id, ch := range b.pending {
		close(ch)
		delete(b.pending, id)
	}
	b.mu.Unlock()
}

func (b *Bridge) handshake(ctx context.Context) error {
	_, err := b.call(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "anywhered", "version": "1"},
	}, 30*time.Second)
	if err != nil {
		return fmt.Errorf("openclaw initialize: %w", err)
	}
	return b.notify("notifications/initialized", map[string]any{})
}

func (b *Bridge) write(payload any) error {
	line, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return fmt.Errorf("openclaw bridge closed")
	}
	_, err = b.stdin.Write(append(line, '\n'))
	return err
}

func (b *Bridge) notify(method string, params any) error {
	return b.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (b *Bridge) call(ctx context.Context, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, fmt.Errorf("openclaw bridge closed")
	}
	b.nextID++
	id := b.nextID
	ch := make(chan rpcResponse, 1)
	b.pending[id] = ch
	b.mu.Unlock()

	if err := b.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
		return nil, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case resp, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("openclaw bridge closed during %s", method)
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("openclaw %s: %s", method, resp.Error.Message)
		}
		return resp.Result, nil
	case <-timer.C:
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
		return nil, fmt.Errorf("openclaw %s timed out", method)
	case <-ctx.Done():
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
		return nil, ctx.Err()
	}
}

// callTool invokes an MCP tool and returns its text content joined together.
func (b *Bridge) callTool(ctx context.Context, name string, args map[string]any, timeout time.Duration) (string, error) {
	raw, err := b.call(ctx, "tools/call", map[string]any{"name": name, "arguments": args}, timeout)
	if err != nil {
		return "", err
	}
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("openclaw %s: bad result: %w", name, err)
	}
	var sb strings.Builder
	for _, c := range out.Content {
		sb.WriteString(c.Text)
	}
	if out.IsError {
		return "", fmt.Errorf("openclaw %s: %s", name, strings.TrimSpace(sb.String()))
	}
	return sb.String(), nil
}

// Send posts text into an OpenClaw conversation.
func (b *Bridge) Send(ctx context.Context, sessionKey, text string) error {
	if sessionKey == "" || strings.TrimSpace(text) == "" {
		return nil
	}
	_, err := b.callTool(ctx, "messages_send", map[string]any{
		"session_key": sessionKey,
		"text":        text,
	}, 60*time.Second)
	return err
}

// SendableKey returns the session key that can actually be delivered to for the
// conversation the configured key names.
//
// This exists because OpenClaw's own session key is not always usable. For the
// WeChat channel it lowercases the recipient id when building the key, while the
// recipient itself — and the context token stored against it — keep their
// original case. Sending with the published key finds no context token and
// Tencent answers "sendMessage ret=-2 errmsg=prepare failed", forever, for a
// conversation that is otherwise perfectly alive. That cost a night of dropped
// notifications and looked exactly like a broken channel.
//
// So ask which conversations exist and prefer the one whose recipient matches
// case-insensitively, rebuilding the key around the recipient as reported. On
// any doubt the configured key is returned unchanged: a guess here is worse
// than the caller's own configuration.
func (b *Bridge) SendableKey(ctx context.Context, sessionKey string) string {
	raw, err := b.callTool(ctx, "conversations_list", map[string]any{"limit": 200}, 30*time.Second)
	if err != nil {
		return sessionKey
	}
	return sendableKey(raw, sessionKey)
}

// sendableKey picks the deliverable form of sessionKey out of a
// conversations_list result. Kept separate from the call so it can be tested
// against a real recorded payload: this is a repair for somebody else's quirk,
// so it has to keep working when their output shifts, and the way it broke the
// first time was a parsing detail (see below), not the idea.
func sendableKey(listing, sessionKey string) string {
	var out struct {
		Conversations []struct {
			SessionKey string `json:"sessionKey"`
			To         string `json:"to"`
		} `json:"conversations"`
	}
	// The tool prefixes its JSON with a human-readable line ("conversations: 2"),
	// so parse from the first brace rather than the first byte.
	body := listing
	if i := strings.Index(body, "{"); i > 0 {
		body = body[i:]
	}
	if json.Unmarshal([]byte(body), &out) != nil {
		return sessionKey
	}
	for _, c := range out.Conversations {
		if c.SessionKey == "" || c.To == "" {
			continue
		}
		if !strings.EqualFold(c.SessionKey, sessionKey) {
			continue
		}
		// The key with the recipient spelled the way the channel spells it.
		if i := strings.LastIndex(c.SessionKey, ":"); i >= 0 {
			return c.SessionKey[:i+1] + c.To
		}
	}
	return sessionKey
}

// Close terminates the bridge process.
func (b *Bridge) Close() {
	b.mu.Lock()
	b.closed = true
	stdin := b.stdin
	b.mu.Unlock()
	if stdin != nil {
		_ = stdin.Close()
	}
	if b.cmd != nil && b.cmd.Process != nil {
		_ = b.cmd.Process.Kill()
		_ = b.cmd.Wait()
	}
}
