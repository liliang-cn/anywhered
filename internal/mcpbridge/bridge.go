// Package mcpbridge implements a minimal Model Context Protocol (MCP) server
// over stdio. It exposes the platform Tool Server's five tools to any MCP
// client (claude-code is the primary consumer) without requiring the client
// to know about the UDS endpoint.
//
// MCP wire format (JSON-RPC 2.0 over stdio):
//
//	→ {"jsonrpc":"2.0","id":1,"method":"initialize","params":{...}}
//	← {"jsonrpc":"2.0","id":1,"result":{...}}
//	→ {"jsonrpc":"2.0","id":2,"method":"tools/list"}
//	← {"jsonrpc":"2.0","id":2,"result":{"tools":[...]}}
//	→ {"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"shell.run","arguments":{...}}}
//	← {"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"..."}]}}
//
// Tools mirror the toolserver HTTP endpoints 1:1. We POST to the UDS and
// translate the JSON response back into MCP's text-content shape.
package mcpbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"
)

// Run reads JSON-RPC frames from stdin, forwards tool calls to the UDS at
// socketPath, and writes responses to stdout. It blocks until stdin closes
// or ctx is cancelled.
func Run(ctx context.Context, socketPath string) error {
	if socketPath == "" {
		return errors.New("mcpbridge: socket path required")
	}
	// No client-level Timeout: it would cap EVERY tool call at one value,
	// but human.await is a deliberate long-poll (blocks until the operator
	// approves a checkpoint, up to ~30 min) while shell/file calls should
	// stay snappy. We apply per-tool deadlines via request context instead
	// (see toolTimeout / callTool).
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.Dial("unix", socketPath)
			},
		},
	}
	br := &bridge{client: client, in: bufio.NewReader(os.Stdin), out: os.Stdout}
	return br.loop(ctx)
}

type bridge struct {
	client *http.Client
	in     *bufio.Reader
	out    io.Writer
}

func (b *bridge) loop(ctx context.Context) error {
	dec := json.NewDecoder(b.in)
	for {
		if ctx.Err() != nil {
			return nil
		}
		var msg map[string]any
		if err := dec.Decode(&msg); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		go b.handle(msg) // each request is independent; allow parallel tool calls
	}
}

func (b *bridge) handle(msg map[string]any) {
	id := msg["id"]
	method, _ := msg["method"].(string)
	params, _ := msg["params"].(map[string]any)
	switch method {
	case "initialize":
		b.reply(id, map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    "aas-tools",
				"version": "0.1.0",
			},
		})
	case "tools/list":
		b.reply(id, map[string]any{"tools": toolList()})
	case "tools/call":
		name, _ := params["name"].(string)
		args, _ := params["arguments"].(map[string]any)
		b.callTool(id, name, args)
	case "notifications/initialized", "shutdown":
		b.reply(id, map[string]any{})
	default:
		// Unknown method; reply with error per JSON-RPC spec.
		b.replyErr(id, -32601, "method not found: "+method)
	}
}

func (b *bridge) callTool(id any, name string, args map[string]any) {
	httpPath := mapToolToPath(name)
	if httpPath == "" {
		b.replyErr(id, -32602, "unknown tool: "+name)
		return
	}
	body, _ := json.Marshal(args)
	ctx, cancel := context.WithTimeout(context.Background(), toolTimeout(name))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", "http://uds"+httpPath, bytes.NewReader(body))
	if err != nil {
		b.replyErr(id, -32000, err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		b.replyErr(id, -32000, err.Error())
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		b.replyErr(id, -32000, fmt.Sprintf("tool %s failed: %s", name, raw))
		return
	}
	// Wrap the JSON response into MCP's content array. Returning text lets
	// any MCP client render it without needing to know our schema.
	b.reply(id, map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": string(raw)},
		},
	})
}

func (b *bridge) reply(id any, result any) {
	b.write(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}

func (b *bridge) replyErr(id any, code int, message string) {
	b.write(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	})
}

func (b *bridge) write(v any) {
	out, _ := json.Marshal(v)
	_, _ = fmt.Fprintln(b.out, string(out))
}

// toolTimeout returns the per-tool HTTP deadline. human.await is a long-poll
// that blocks until the operator answers a checkpoint (the toolserver caps it
// at 1800s); give it a hair more so the toolserver's own timeout fires first
// with a clean 504 rather than the bridge severing the connection. Everything
// else gets a snappy ceiling so a hung shell command can't wedge the agent.
func toolTimeout(name string) time.Duration {
	if name == "human.await" {
		return 1830 * time.Second
	}
	return 120 * time.Second
}

// mapToolToPath translates a public MCP tool name to the corresponding HTTP
// path on the Tool Server.
func mapToolToPath(name string) string {
	switch name {
	case "human.await":
		return "/v1/human.await"
	}
	return ""
}

// toolList returns the JSON-schema-shaped descriptions claude / other MCP
// clients use to know what tools they can invoke.
func toolList() []map[string]any {
	return []map[string]any{
		{
			"name":        "human.await",
			"description": "BLOCKING: pause and wait for the human operator (via the anywhere phone app) to approve, edit, or cancel the current step. Emits a 'human_input_required' event with the stage, summary, and options so the app can render a confirmation card. Returns the operator's response as a free-form JSON object whose shape depends on the stage (e.g. {\"approved\": true}, {\"edits\": {...}}). Use this at every meaningful checkpoint (before running a dangerous command, before applying large edits, pre-deploy, etc.) when running headless; do not use in interactive chat where the user can just answer directly.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"stage":           map[string]any{"type": "string", "description": "Short identifier for the checkpoint, e.g. 'review_plan' or 'pre_delete'."},
					"summary":         map[string]any{"type": "string", "description": "Markdown summary the app shows in the confirmation card."},
					"options":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Suggested response options (e.g. ['go', 'edit', 'cancel'])."},
					"extra":           map[string]any{"type": "object", "description": "Optional structured payload the app may render."},
					"timeout_seconds": map[string]any{"type": "integer", "description": "Max time to wait. Default 1800 (30 min)."},
				},
				"required": []string{"stage"},
			},
		},
	}
}
