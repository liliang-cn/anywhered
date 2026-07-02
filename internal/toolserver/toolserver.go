// Package toolserver is a per-run HTTP-over-UDS gateway the agent's child
// process calls through the mcpbridge. anywhere currently exposes only the
// human.await tool (the HITL approval gate); shell/file/artifact tools from
// agent-as-a-service can be added later. Trimmed from that project's toolserver.
package toolserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/liliang-cn/anywhered/internal/events"
)

// HumanGate is the subset of *checkpoints.Registry the toolserver needs. Kept
// as an interface so the package doesn't import internal/checkpoints directly.
type HumanGate interface {
	Await(ctx context.Context, p HumanPending) (map[string]any, error)
}

// HumanPending mirrors checkpoints.Pending in a toolserver-local shape.
type HumanPending struct {
	CheckpointID string
	RunID        string
	Stage        string
	Summary      string
	Options      []string
	Extra        map[string]any
}

// EmitFn publishes an out-of-band canonical event (human_input_required /
// human_input_received) on the run's event stream.
type EmitFn func(eventType string, payload map[string]any)

// Config holds the per-run dependencies.
type Config struct {
	RunID string
	Human HumanGate // nil disables /v1/human.await (returns 503)
	Emit  EmitFn    // nil disables event emission
}

// Server bundles the UDS listener and handler. Each run gets its own Server.
type Server struct {
	cfg      Config
	srv      *http.Server
	socket   string
	listener net.Listener
}

// New creates a Server bound to socketPath (deleted on Stop).
func New(socketPath string, cfg Config) (*Server, error) {
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o755); err != nil {
		return nil, err
	}
	_ = os.Remove(socketPath)
	l, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	s := &Server{cfg: cfg, socket: socketPath, listener: l}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/human.await", s.handleHumanAwait)
	s.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	return s, nil
}

func (s *Server) Start() {
	go func() {
		if err := s.srv.Serve(s.listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Warn("toolserver serve", "err", err)
		}
	}()
}

func (s *Server) SocketPath() string { return s.socket }

func (s *Server) Stop(ctx context.Context) {
	if s.srv != nil {
		_ = s.srv.Shutdown(ctx)
	}
	_ = os.Remove(s.socket)
}

// handleHumanAwait blocks the calling agent until an operator answers (via the
// /control respond message), emitting human_input_required first and
// human_input_received after.
func (s *Server) handleHumanAwait(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Human == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("human gate not configured for this run"))
		return
	}
	var body struct {
		Stage          string         `json:"stage"`
		Summary        string         `json:"summary"`
		Options        []string       `json:"options"`
		Extra          map[string]any `json:"extra"`
		TimeoutSeconds int            `json:"timeout_seconds"`
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid json: %w", err))
		return
	}
	if body.Stage == "" {
		writeErr(w, http.StatusBadRequest, errors.New("stage is required"))
		return
	}
	if body.TimeoutSeconds <= 0 {
		body.TimeoutSeconds = 1800
	}

	checkpointID := newCheckpointID()
	pending := HumanPending{
		CheckpointID: checkpointID,
		RunID:        s.cfg.RunID,
		Stage:        body.Stage,
		Summary:      body.Summary,
		Options:      body.Options,
		Extra:        body.Extra,
	}

	if s.cfg.Emit != nil {
		s.cfg.Emit(events.TypeHumanInputRequired, map[string]any{
			"checkpoint_id": checkpointID,
			"stage":         body.Stage,
			"summary":       body.Summary,
			"options":       body.Options,
			"extra":         body.Extra,
		})
	}

	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(body.TimeoutSeconds)*time.Second)
	defer cancel()

	resp, err := s.cfg.Human.Await(ctx, pending)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			writeErr(w, http.StatusGatewayTimeout, errors.New("timeout waiting for human response"))
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}

	if s.cfg.Emit != nil {
		s.cfg.Emit(events.TypeHumanInputReceived, map[string]any{
			"checkpoint_id": checkpointID,
			"stage":         body.Stage,
			"response":      resp,
		})
	}
	writeJSON(w, http.StatusOK, resp)
}

func newCheckpointID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "ck_" + hex.EncodeToString(b[:])
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": err.Error()},
	})
}
