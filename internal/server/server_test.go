package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/liliang-cn/agentexec"
	"github.com/liliang-cn/anywhered/internal/checkpoints"
	"github.com/liliang-cn/anywhered/internal/events"
	"github.com/liliang-cn/anywhered/internal/inbox"
	"github.com/liliang-cn/anywhered/internal/orchestrator"
	"github.com/liliang-cn/anywhered/internal/push"
	"github.com/liliang-cn/anywhered/internal/termsession"

	"net/http/httptest"
)

// fast test provider (no sleep, unlike the echo provider).
type fastProvider struct{ script string }

func (fastProvider) Name() string { return "fast" }
func (fastProvider) Capabilities() agentexec.Capabilities {
	return agentexec.Capabilities{SupportsPTY: true}
}
func (p fastProvider) NewSession() agentexec.Session { return &fastSession{script: p.script} }

type fastSession struct{ script string }

func (s *fastSession) BuildCommand(ctx context.Context, req agentexec.Request) (agentexec.CommandSpec, error) {
	return agentexec.CommandSpec{Argv: []string{"/bin/sh", "-c", s.script}}, nil
}
func (s *fastSession) ParseChunk(chunk []byte) ([]agentexec.Event, error) {
	return []agentexec.Event{{Type: events.TypeAgentMessage, Payload: map[string]any{"text": string(chunk)}}}, nil
}
func (s *fastSession) Finalize(ctx context.Context, full []byte, exit int) (agentexec.Result, []agentexec.Event, error) {
	return agentexec.Result{ExitCode: exit, Summary: "done"}, nil, nil
}
func (s *fastSession) SessionID() string { return "" }

func newTestServer(t *testing.T, script string) (*httptest.Server, *checkpoints.Registry) {
	t.Helper()
	reg := agentexec.NewRegistry()
	reg.Register(fastProvider{script: script})
	cps := checkpoints.New()
	mgr := orchestrator.NewManager(reg, events.NewBus(), cps, nil)
	term := termsession.NewManager()
	ts := httptest.NewServer(New(mgr, cps, term, nil, inbox.New(""), nil, "").Handler())
	t.Cleanup(ts.Close)
	return ts, cps
}

func wsURL(httpURL, path string) string {
	return "ws" + strings.TrimPrefix(httpURL, "http") + path
}

func dialControl(t *testing.T, ctx context.Context, ts *httptest.Server) *websocket.Conn {
	t.Helper()
	c, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/control"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func send(t *testing.T, ctx context.Context, c *websocket.Conn, m clientMsg) {
	t.Helper()
	data, _ := json.Marshal(m)
	if err := c.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatal(err)
	}
}

func recv(t *testing.T, ctx context.Context, c *websocket.Conn) serverMsg {
	t.Helper()
	_, data, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var m serverMsg
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestCreateSubscribeReceivesEvents(t *testing.T) {
	ts, _ := newTestServer(t, "echo subscribed-output")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	c := dialControl(t, ctx, ts)
	defer c.Close(websocket.StatusNormalClosure, "")

	send(t, ctx, c, clientMsg{Type: "create_run", Provider: "fast", Prompt: "p", Cwd: t.TempDir()})
	created := recv(t, ctx, c)
	if created.Type != "created" || created.ID == "" {
		t.Fatalf("unexpected create reply: %+v", created)
	}

	send(t, ctx, c, clientMsg{Type: "subscribe", RunID: created.ID})

	var sawMessage, sawCompleted bool
	for !sawCompleted {
		m := recv(t, ctx, c)
		if m.Type != "event" || m.Event == nil {
			continue
		}
		switch m.Event.Type {
		case events.TypeAgentMessage:
			sawMessage = true
		case events.TypeRunCompleted:
			sawCompleted = true
		}
	}
	if !sawMessage {
		t.Fatal("never received an agent.message event")
	}
}

func TestRespondResolvesCheckpoint(t *testing.T) {
	ts, cps := newTestServer(t, "true")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := dialControl(t, ctx, ts)
	defer c.Close(websocket.StatusNormalClosure, "")

	resp, err := cps.Open(checkpoints.Pending{CheckpointID: "c1", RunID: "r1", Stage: "approve"})
	if err != nil {
		t.Fatal(err)
	}

	send(t, ctx, c, clientMsg{Type: "respond", CheckpointID: "c1", Response: map[string]any{"decision": "approve"}})
	ack := recv(t, ctx, c)
	if ack.Type != "responded" {
		t.Fatalf("expected responded ack, got %+v", ack)
	}

	select {
	case got := <-resp:
		if got["decision"] != "approve" {
			t.Fatalf("checkpoint got wrong response: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("checkpoint was never resolved")
	}
}

func TestTerminalReplaysScrollback(t *testing.T) {
	ts, _ := newTestServer(t, "echo terminal-hello; sleep 1")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	c := dialControl(t, ctx, ts)
	defer c.Close(websocket.StatusNormalClosure, "")

	send(t, ctx, c, clientMsg{Type: "create_run", Provider: "fast", Prompt: "p", Cwd: t.TempDir()})
	id := recv(t, ctx, c).ID

	time.Sleep(300 * time.Millisecond) // let echo produce output into scrollback

	tc, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/terminal")+"?id="+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tc.Close(websocket.StatusNormalClosure, "")

	var sb strings.Builder
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rctx, rcancel := context.WithTimeout(ctx, 600*time.Millisecond)
		_, data, err := tc.Read(rctx)
		rcancel()
		if err != nil {
			continue
		}
		sb.Write(data)
		if strings.Contains(sb.String(), "terminal-hello") {
			return
		}
	}
	t.Fatalf("terminal never delivered scrollback, got %q", sb.String())
}

func TestTerminalSessionBidirectional(t *testing.T) {
	ts, _ := newTestServer(t, "true")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	c := dialControl(t, ctx, ts)
	defer c.Close(websocket.StatusNormalClosure, "")

	// `cat` echoes back whatever we send into the PTY.
	send(t, ctx, c, clientMsg{Type: "term_create", Cmd: "cat"})
	created := recv(t, ctx, c)
	if created.Type != "term_created" || created.ID == "" {
		t.Fatalf("unexpected term_create reply: %+v", created)
	}

	dc, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/termdata")+"?id="+created.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dc.Close(websocket.StatusNormalClosure, "")

	if err := dc.Write(ctx, websocket.MessageBinary, []byte("typed-into-terminal\n")); err != nil {
		t.Fatal(err)
	}

	var sb strings.Builder
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rctx, rcancel := context.WithTimeout(ctx, 600*time.Millisecond)
		_, data, err := dc.Read(rctx)
		rcancel()
		if err != nil {
			continue
		}
		sb.Write(data)
		if strings.Contains(sb.String(), "typed-into-terminal") {
			return
		}
	}
	t.Fatalf("terminal session never echoed input, got %q", sb.String())
}

func TestFileChannel(t *testing.T) {
	ts, _ := newTestServer(t, "true")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := dialControl(t, ctx, ts)
	defer c.Close(websocket.StatusNormalClosure, "")

	dir := t.TempDir()
	target := dir + "/sub/note.txt"

	// write
	send(t, ctx, c, clientMsg{Type: "file_write", Path: target, Content: "anywhere-file-ok"})
	if w := recv(t, ctx, c); w.Type != "file_written" || w.Bytes == 0 {
		t.Fatalf("unexpected write reply: %+v", w)
	}
	// read back
	send(t, ctx, c, clientMsg{Type: "file_read", Path: target})
	r := recv(t, ctx, c)
	if r.Type != "file" {
		t.Fatalf("unexpected read reply: %+v", r)
	}
	dec, _ := base64.StdEncoding.DecodeString(r.ContentB64)
	if string(dec) != "anywhere-file-ok" {
		t.Fatalf("read mismatch: %q", dec)
	}
	// list the dir
	send(t, ctx, c, clientMsg{Type: "file_list", Path: dir + "/sub"})
	l := recv(t, ctx, c)
	if l.Type != "files" || len(l.Files) != 1 || l.Files[0].Name != "note.txt" {
		t.Fatalf("unexpected list reply: %+v", l)
	}
}

func TestRegisterPush(t *testing.T) {
	reg := agentexec.NewRegistry()
	reg.Register(fastProvider{script: "true"})
	cps := checkpoints.New()
	mgr := orchestrator.NewManager(reg, events.NewBus(), cps, nil)
	pusher, _ := push.NewFromEnv(t.TempDir())
	ts := httptest.NewServer(New(mgr, cps, termsession.NewManager(), pusher, inbox.New(""), nil, "").Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/control"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(websocket.StatusNormalClosure, "")

	send(t, ctx, c, clientMsg{Type: "register_push", DeviceToken: "abc123"})
	if r := recv(t, ctx, c); r.Type != "push_registered" {
		t.Fatalf("unexpected reply: %+v", r)
	}
	if toks := pusher.Tokens(); len(toks) != 1 || toks[0] != "abc123" {
		t.Fatalf("token not registered: %v", toks)
	}
}
