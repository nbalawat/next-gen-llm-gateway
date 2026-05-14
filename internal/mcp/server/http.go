package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/protocol"
)

// SessionHeader is the canonical MCP Streamable HTTP session header.
const SessionHeader = "Mcp-Session-Id"

// MaxRequestBytes caps inbound size to defend against DoS.
const MaxRequestBytes = 4 << 20 // 4 MiB

// Server is an http.Handler implementing the Streamable HTTP MCP transport.
type Server struct {
	Dispatcher *Dispatcher
	Sessions   SessionStore
	Logger     *slog.Logger
	GatewayInfo protocol.Implementation
}

func NewServer(d *Dispatcher, s SessionStore, info protocol.Implementation, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{
		Dispatcher:  d,
		Sessions:    s,
		Logger:      logger,
		GatewayInfo: info,
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		// MCP Streamable HTTP allows a GET to open an event stream from
		// the server to the client (for notifications). v1 returns 405
		// since we don't yet ship server-initiated notifications.
		http.Error(w, "GET event stream not supported in v1", http.StatusMethodNotAllowed)
		return
	case http.MethodPost:
		s.handlePOST(w, r)
		return
	case http.MethodDelete:
		s.handleDELETE(w, r)
		return
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handlePOST(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxRequestBytes))
	if err != nil {
		s.writeError(w, nil, protocol.CodeParseError, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	var msg protocol.Message
	if err := json.Unmarshal(body, &msg); err != nil {
		s.writeError(w, nil, protocol.CodeParseError, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if msg.JSONRPC != protocol.JSONRPCVersion {
		s.writeError(w, msg.ID, protocol.CodeInvalidRequest, "jsonrpc must be 2.0", http.StatusBadRequest)
		return
	}

	// initialize is the only method allowed without a session.
	if msg.Method == protocol.MethodInitialize {
		s.handleInitialize(w, r, &msg)
		return
	}

	sessionID := r.Header.Get(SessionHeader)
	if sessionID == "" {
		s.writeError(w, msg.ID, protocol.CodeInvalidRequest, "missing "+SessionHeader, http.StatusBadRequest)
		return
	}
	if !s.Sessions.Touch(sessionID) {
		s.writeError(w, msg.ID, protocol.CodeInvalidRequest, "unknown session", http.StatusNotFound)
		return
	}

	switch msg.Method {
	case protocol.MethodNotifyInitialized:
		// Notification; no reply expected.
		w.WriteHeader(http.StatusAccepted)
		return
	case protocol.MethodToolsList:
		s.handleToolsList(w, r, &msg)
		return
	case protocol.MethodToolsCall:
		s.handleToolsCall(w, r, &msg)
		return
	case protocol.MethodShutdown:
		_ = s.Sessions.Delete(sessionID)
		s.writeResult(w, msg.ID, struct{}{})
		return
	default:
		s.writeError(w, msg.ID, protocol.CodeMethodNotFound, "method not supported: "+msg.Method, http.StatusBadRequest)
	}
}

func (s *Server) handleDELETE(w http.ResponseWriter, r *http.Request) {
	id := r.Header.Get(SessionHeader)
	if id == "" {
		http.Error(w, "missing session header", http.StatusBadRequest)
		return
	}
	_ = s.Sessions.Delete(id)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleInitialize(w http.ResponseWriter, r *http.Request, msg *protocol.Message) {
	var params protocol.InitializeParams
	_ = json.Unmarshal(msg.Params, &params)

	sessionID := NewSessionID()
	_ = s.Sessions.Create(Session{
		ID:              sessionID,
		CreatedAt:       time.Now(),
		ProtocolVersion: params.ProtocolVersion,
		LastSeen:        time.Now(),
	})

	result := protocol.InitializeResult{
		ProtocolVersion: protocol.ProtocolVersion,
		Capabilities: protocol.ServerCapabilities{
			Tools: &protocol.ToolsCapability{ListChanged: false},
		},
		ServerInfo: s.GatewayInfo,
	}
	w.Header().Set(SessionHeader, sessionID)
	s.writeResult(w, msg.ID, result)
}

func (s *Server) handleToolsList(w http.ResponseWriter, r *http.Request, msg *protocol.Message) {
	tools := s.Dispatcher.ListAllTools()
	s.writeResult(w, msg.ID, protocol.ToolsListResult{Tools: tools})
}

func (s *Server) handleToolsCall(w http.ResponseWriter, r *http.Request, msg *protocol.Message) {
	var p protocol.ToolCallParams
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.writeError(w, msg.ID, protocol.CodeInvalidParams, "tools/call params: "+err.Error(), http.StatusBadRequest)
		return
	}
	if p.Name == "" {
		s.writeError(w, msg.ID, protocol.CodeInvalidParams, "tools/call: name required", http.StatusBadRequest)
		return
	}
	res, err := s.Dispatcher.CallTool(r.Context(), p.Name, p.Arguments)
	if err != nil {
		s.writeError(w, msg.ID, protocol.CodeServerError, err.Error(), http.StatusBadGateway)
		return
	}
	s.writeResult(w, msg.ID, res)
}

func (s *Server) writeResult(w http.ResponseWriter, id protocol.ID, result any) {
	resp, _ := protocol.NewResultResponse(id, result)
	body, _ := json.Marshal(resp)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (s *Server) writeError(w http.ResponseWriter, id protocol.ID, code int, message string, httpStatus int) {
	resp := protocol.NewErrorResponse(id, code, message, nil)
	body, _ := json.Marshal(resp)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	_, _ = w.Write(body)
}
