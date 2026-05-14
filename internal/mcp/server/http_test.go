package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/protocol"
	mcpreg "github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/registry"
)

// buildServer wires a Dispatcher around a real stdio.Client whose
// remote end is an in-process protocol stub running over io.Pipe.
// No mocks: the bytes that cross the client/server boundary are real
// MCP JSON-RPC frames.
func buildServer(t *testing.T, serverID string, tools []protocol.Tool) (*Server, *protocolStub) {
	t.Helper()
	reg := mcpreg.New()
	reg.RegisterServer(mcpreg.UpstreamServer{ID: serverID, Transport: mcpreg.TransportStdio})
	d := NewDispatcher(reg)
	client, stub := newStubBackedUpstream(t, tools)
	d.Clients[serverID] = client
	if err := d.Bootstrap(context.Background(), protocol.Implementation{Name: "test", Version: "0"}); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	return NewServer(d, NewMemorySessionStore(), protocol.Implementation{Name: "agent-mcp-gateway", Version: "0.1.0"}, nil), stub
}

func doRPC(t *testing.T, srv *httptest.Server, sessionID string, msg protocol.Message) (*http.Response, protocol.Message) {
	t.Helper()
	body, _ := json.Marshal(msg)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	if sessionID != "" {
		req.Header.Set(SessionHeader, sessionID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	var out protocol.Message
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusNoContent {
		_ = json.NewDecoder(resp.Body).Decode(&out)
	}
	return resp, out
}

func TestServer_InitializeMintsSession(t *testing.T) {
	server, _ := buildServer(t, "pg", []protocol.Tool{
		{Name: "query", InputSchema: map[string]any{"type": "object"}},
	})
	mux := http.NewServeMux()
	mux.Handle("/mcp", server)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	init, _ := protocol.NewRequest(json.RawMessage(`1`), protocol.MethodInitialize,
		protocol.InitializeParams{ProtocolVersion: protocol.ProtocolVersion})
	resp, _ := doRPC(t, srv, "", init)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: %d", resp.StatusCode)
	}
	sid := resp.Header.Get(SessionHeader)
	if sid == "" {
		t.Fatal("session header not returned")
	}
	if len(sid) < 16 {
		t.Errorf("session id too short: %q", sid)
	}
}

func TestServer_ToolsListNamespaced(t *testing.T) {
	server, _ := buildServer(t, "pg", []protocol.Tool{
		{Name: "query", InputSchema: map[string]any{"type": "object"}},
		{Name: "write_row", InputSchema: map[string]any{"type": "object"}},
	})
	mux := http.NewServeMux()
	mux.Handle("/mcp", server)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	init, _ := protocol.NewRequest(json.RawMessage(`1`), protocol.MethodInitialize, protocol.InitializeParams{ProtocolVersion: protocol.ProtocolVersion})
	resp, _ := doRPC(t, srv, "", init)
	sid := resp.Header.Get(SessionHeader)

	listReq, _ := protocol.NewRequest(json.RawMessage(`2`), protocol.MethodToolsList, struct{}{})
	_, listResp := doRPC(t, srv, sid, listReq)
	var tlr protocol.ToolsListResult
	if err := json.Unmarshal(listResp.Result, &tlr); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if len(tlr.Tools) != 2 {
		t.Fatalf("tools count: %v", tlr.Tools)
	}
	gotNames := []string{tlr.Tools[0].Name, tlr.Tools[1].Name}
	wantNames := []string{"pg__query", "pg__write_row"}
	for i := range gotNames {
		if gotNames[i] != wantNames[i] {
			t.Errorf("tool name[%d]: got %q, want %q", i, gotNames[i], wantNames[i])
		}
	}
}

func TestServer_ToolsCallDispatches(t *testing.T) {
	server, stub := buildServer(t, "pg", []protocol.Tool{
		{Name: "query", InputSchema: map[string]any{"type": "object"}},
	})
	mux := http.NewServeMux()
	mux.Handle("/mcp", server)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	init, _ := protocol.NewRequest(json.RawMessage(`1`), protocol.MethodInitialize, protocol.InitializeParams{ProtocolVersion: protocol.ProtocolVersion})
	resp, _ := doRPC(t, srv, "", init)
	sid := resp.Header.Get(SessionHeader)

	callReq, _ := protocol.NewRequest(json.RawMessage(`2`), protocol.MethodToolsCall, protocol.ToolCallParams{
		Name:      "pg__query",
		Arguments: map[string]any{"sql": "select 1"},
	})
	_, callResp := doRPC(t, srv, sid, callReq)
	if callResp.Error != nil {
		t.Fatalf("error: %+v", callResp.Error)
	}
	var res protocol.ToolCallResult
	_ = json.Unmarshal(callResp.Result, &res)
	if len(res.Content) != 1 || res.Content[0].Text != "ok:query" {
		t.Errorf("content: %+v", res.Content)
	}
	// Verify the upstream observed the call with the unqualified name.
	calls := stub.Calls()
	if len(calls) != 1 || calls[0].Name != "query" {
		t.Errorf("upstream calls: %v", calls)
	}
}

func TestServer_RejectsMissingSession(t *testing.T) {
	server, _ := buildServer(t, "x", nil)
	mux := http.NewServeMux()
	mux.Handle("/mcp", server)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	req, _ := protocol.NewRequest(json.RawMessage(`1`), protocol.MethodToolsList, struct{}{})
	resp, msg := doRPC(t, srv, "", req)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: %d", resp.StatusCode)
	}
	if msg.Error == nil || msg.Error.Code != protocol.CodeInvalidRequest {
		t.Errorf("error: %+v", msg.Error)
	}
}

func TestServer_UnknownMethodReturnsError(t *testing.T) {
	server, _ := buildServer(t, "x", nil)
	mux := http.NewServeMux()
	mux.Handle("/mcp", server)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	init, _ := protocol.NewRequest(json.RawMessage(`1`), protocol.MethodInitialize, protocol.InitializeParams{ProtocolVersion: protocol.ProtocolVersion})
	resp, _ := doRPC(t, srv, "", init)
	sid := resp.Header.Get(SessionHeader)

	req, _ := protocol.NewRequest(json.RawMessage(`2`), "made_up_method", struct{}{})
	_, msg := doRPC(t, srv, sid, req)
	if msg.Error == nil || msg.Error.Code != protocol.CodeMethodNotFound {
		t.Errorf("expected method_not_found, got: %+v", msg.Error)
	}
}

func TestServer_DeleteSession(t *testing.T) {
	server, _ := buildServer(t, "x", nil)
	mux := http.NewServeMux()
	mux.Handle("/mcp", server)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	init, _ := protocol.NewRequest(json.RawMessage(`1`), protocol.MethodInitialize, protocol.InitializeParams{ProtocolVersion: protocol.ProtocolVersion})
	resp, _ := doRPC(t, srv, "", init)
	sid := resp.Header.Get(SessionHeader)
	if server.Sessions.Count() != 1 {
		t.Fatalf("session not created")
	}

	delReq, _ := http.NewRequest(http.MethodDelete, srv.URL+"/mcp", nil)
	delReq.Header.Set(SessionHeader, sid)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE: %v", err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Errorf("status: %d", delResp.StatusCode)
	}
	if server.Sessions.Count() != 0 {
		t.Errorf("session not deleted")
	}
}
