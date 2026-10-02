package server

import (
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/liliang-cn/anywhered/internal/mcpserver"
)

// The MCP tools are also served over HTTP, not only over stdio.
//
// Spawning `anywhered mcp` as a stdio subprocess requires the chat assistant to
// be on this machine. It is not: OpenClaw runs on another box on the LAN (and a
// standby beside it), which is why its config had this daemon registered as
// /opt/homebrew/bin/anywhered — a macOS path that does not exist there, so the
// probe failed and the server sat disabled. A URL has no such problem, and the
// daemon already listens beyond loopback and already authenticates every
// endpoint with the pairing token.

// mcpPath is where the streamable-HTTP transport is mounted.
const mcpPath = "/mcp"

// handleMCP serves the session tools over MCP's streamable HTTP transport.
//
// Stateful, despite nothing here being a conversation: every tool answers from
// the daemon's live state, so sessions buy nothing. They are on because clients
// open a GET stream to receive server-sent events, and the SDK answers GET with
// 405 in stateless mode — OpenClaw's probe fails outright on that. A session
// costs a map entry; a failover simply starts a new one.
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if !s.mcpAuthed(w, r) {
		return
	}
	s.mcpHandler().ServeHTTP(w, r)
}

// mcpHandler builds the transport lazily so the token is read once, here, and
// the tools are the same ones `anywhered mcp` exposes over stdio.
func (s *Server) mcpHandler() http.Handler {
	s.mcpOnce.Do(func() {
		// It reaches this daemon the same way the stdio server does — over the
		// loopback API — rather than reaching inside. One code path for the tools
		// means a remote caller and a local one cannot drift apart.
		svc := mcpserver.New("http://127.0.0.1"+s.listenPort(), s.token)
		s.mcp = mcp.NewStreamableHTTPHandler(
			func(*http.Request) *mcp.Server { return svc.Server() },
			nil,
		)
	})
	return s.mcp
}

// mcpAuthed accepts the pairing token as either a query parameter (as every
// other endpoint does) or a bearer header, because an MCP client config is
// usually written in terms of headers and cannot always add a query string.
func (s *Server) mcpAuthed(w http.ResponseWriter, r *http.Request) bool {
	if s.token == "" {
		return true
	}
	if r.URL.Query().Get("token") == s.token {
		return true
	}
	if h := r.Header.Get("Authorization"); strings.TrimPrefix(h, "Bearer ") == s.token {
		return true
	}
	http.Error(w, "unauthorized", http.StatusUnauthorized)
	return false
}

// SetPort records the port the daemon actually bound, so the MCP transport can
// call back into it. Defaults to the documented one when never set.
func (s *Server) SetPort(port string) { s.port = port }

func (s *Server) listenPort() string {
	if s.port == "" {
		return ":47823"
	}
	return ":" + strings.TrimPrefix(s.port, ":")
}
