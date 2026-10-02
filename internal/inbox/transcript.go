package inbox

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
)

// TranscriptEvents reads a Claude Code JSONL transcript and returns the WHOLE
// conversation — every user prompt, every assistant text block, and every tool
// call, in order — mapped onto inbox Events so the app renders them with its
// existing session bubbles. This is the complete output, not the lossy hook feed.
// Only the most recent `limit` items are returned (0 = all) to bound the payload.
func TranscriptEvents(path string, limit int) []Event {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []Event
	var seq int64
	add := func(e Event) {
		seq++
		e.Seq = seq
		e.ID = "tr" + strconv.FormatInt(seq, 10)
		out = append(out, e)
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		msg, _ := rec["message"].(map[string]any)
		switch rec["type"] {
		case "user":
			if t := transcriptUserText(msg); t != "" {
				add(Event{Type: "UserPromptSubmit", Summary: "you: " + trimLine(t, 120), Text: t})
			}
		case "assistant":
			content, _ := msg["content"].([]any)
			for _, item := range content {
				block, _ := item.(map[string]any)
				switch block["type"] {
				case "text":
					if t, _ := block["text"].(string); strings.TrimSpace(t) != "" {
						add(Event{Type: "Stop", Text: t, Summary: trimLine(t, 120)})
					}
				case "tool_use":
					name, _ := block["name"].(string)
					add(Event{Type: "PreToolUse", Tool: name,
						Summary: toolInputSummary(block),
						Text:    toolInputDetail(name, block)}) // full input → tap to expand
				}
			}
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// transcriptUserText returns the human's typed text for a user line, or "" for a
// tool_result-only carrier line (which isn't a real prompt).
func transcriptUserText(msg map[string]any) string {
	if msg == nil {
		return ""
	}
	switch c := msg["content"].(type) {
	case string:
		return strings.TrimSpace(c)
	case []any:
		var b strings.Builder
		for _, item := range c {
			block, _ := item.(map[string]any)
			if block["type"] == "text" {
				if t, _ := block["text"].(string); t != "" {
					b.WriteString(t)
				}
			}
		}
		return strings.TrimSpace(b.String())
	}
	return ""
}

// toolInputSummary picks a one-liner from a tool_use block's input (command, path…).
func toolInputSummary(block map[string]any) string {
	input, _ := block["input"].(map[string]any)
	for _, k := range []string{"command", "file_path", "path", "pattern", "url", "description", "prompt"} {
		if v, ok := input[k].(string); ok && v != "" {
			return trimLine(v, 120)
		}
	}
	return ""
}

// toolInputDetail renders a tool call's full input for the tap-to-expand view:
// the diff for Edit, the content for Write, the command for Bash, etc. Long
// values are capped so the transcript payload stays bounded.
func toolInputDetail(name string, block map[string]any) string {
	input, _ := block["input"].(map[string]any)
	str := func(k string) string { v, _ := input[k].(string); return v }
	switch name {
	case "Edit", "MultiEdit":
		return join(str("file_path"), "\n\n— old —\n"+cap4k(str("old_string")),
			"\n\n+ new +\n"+cap4k(str("new_string")))
	case "Write":
		return join(str("file_path"), "\n\n"+cap4k(str("content")))
	case "Bash":
		return cap4k(str("command"))
	case "Read":
		return join(str("file_path"), pageHint(input))
	}
	// generic: pretty-print the whole input.
	b, err := json.MarshalIndent(input, "", "  ")
	if err != nil {
		return ""
	}
	return cap4k(string(b))
}

func join(parts ...string) string { return cap4k(strings.Join(parts, "")) }
func cap4k(s string) string {
	if len(s) > 4000 {
		return s[:4000] + "\n…(truncated)"
	}
	return s
}
func pageHint(input map[string]any) string {
	o, ho := input["offset"]
	l, hl := input["limit"]
	if !ho && !hl {
		return ""
	}
	f := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	return "  (offset " + f(o) + ", limit " + f(l) + ")"
}

func trimLine(s string, n int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
