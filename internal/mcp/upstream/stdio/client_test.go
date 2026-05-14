package stdio

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/protocol"
)

// stubServer reads JSON-RPC requests from a pipe and writes canned
// responses. It implements the minimal MCP method set used in v1 so
// the Client can be exercised without a real subprocess.
type stubServer struct {
	in     *bufio.Reader
	out    io.Writer
	close  chan struct{}
	tools  []protocol.Tool
	calls  chan toolCall
}

type toolCall struct {
	name string
	args map[string]any
}

func newStubServer(stdin io.Reader, stdout io.Writer) *stubServer {
	return &stubServer{
		in:    bufio.NewReader(stdin),
		out:   stdout,
		close: make(chan struct{}),
		calls: make(chan toolCall, 32),
	}
}

func (s *stubServer) run() {
	for {
		select {
		case <-s.close:
			return
		default:
		}
		line, err := s.in.ReadBytes('\n')
		if len(line) > 0 {
			var msg protocol.Message
			if err := json.Unmarshal(line, &msg); err == nil {
				s.handle(&msg)
			}
		}
		if err != nil {
			return
		}
	}
}

func (s *stubServer) handle(msg *protocol.Message) {
	if msg.IsNotification() {
		return
	}
	switch msg.Method {
	case protocol.MethodInitialize:
		resp, _ := protocol.NewResultResponse(msg.ID, protocol.InitializeResult{
			ProtocolVersion: protocol.ProtocolVersion,
			Capabilities:    protocol.ServerCapabilities{Tools: &protocol.ToolsCapability{}},
			ServerInfo:      protocol.Implementation{Name: "stub", Version: "0.0.1"},
		})
		s.write(&resp)
	case protocol.MethodToolsList:
		resp, _ := protocol.NewResultResponse(msg.ID, protocol.ToolsListResult{Tools: s.tools})
		s.write(&resp)
	case protocol.MethodToolsCall:
		var p protocol.ToolCallParams
		_ = json.Unmarshal(msg.Params, &p)
		s.calls <- toolCall{name: p.Name, args: p.Arguments}
		var content []protocol.ToolContent
		if p.Name == "echo" {
			text, _ := p.Arguments["text"].(string)
			content = []protocol.ToolContent{{Type: "text", Text: "echo: " + text}}
		} else {
			content = []protocol.ToolContent{{Type: "text", Text: "ok"}}
		}
		resp, _ := protocol.NewResultResponse(msg.ID, protocol.ToolCallResult{Content: content})
		s.write(&resp)
	default:
		s.write(&protocol.Message{
			JSONRPC: protocol.JSONRPCVersion,
			ID:      msg.ID,
			Error: &protocol.Error{
				Code:    protocol.CodeMethodNotFound,
				Message: "unknown method " + msg.Method,
			},
		})
	}
}

func (s *stubServer) write(m *protocol.Message) {
	b, _ := json.Marshal(m)
	_, _ = s.out.Write(append(b, '\n'))
}

func TestClient_InitializeAndListTools(t *testing.T) {
	serverReads, clientWrites := io.Pipe()
	clientReads, serverWrites := io.Pipe()
	srv := newStubServer(serverReads, serverWrites)
	srv.tools = []protocol.Tool{
		{Name: "echo", Description: "echoes its input", InputSchema: map[string]any{"type": "object"}},
		{Name: "add", Description: "adds two numbers", InputSchema: map[string]any{"type": "object"}},
	}
	go srv.run()

	c := NewClient(clientWrites, clientReads, nil, Config{})
	t.Cleanup(func() { _ = c.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	init, err := c.Initialize(ctx, protocol.InitializeParams{
		ProtocolVersion: protocol.ProtocolVersion,
		ClientInfo:      protocol.Implementation{Name: "test-client", Version: "0"},
	})
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if init.ServerInfo.Name != "stub" {
		t.Errorf("server name: %q", init.ServerInfo.Name)
	}

	tools, err := c.ListTools(ctx)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	if len(tools.Tools) != 2 || tools.Tools[0].Name != "echo" {
		t.Errorf("tools: %+v", tools.Tools)
	}
}

func TestClient_CallToolDispatchesAndReturnsResult(t *testing.T) {
	serverReads, clientWrites := io.Pipe()
	clientReads, serverWrites := io.Pipe()
	srv := newStubServer(serverReads, serverWrites)
	srv.tools = []protocol.Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}
	go srv.run()

	c := NewClient(clientWrites, clientReads, nil, Config{})
	t.Cleanup(func() { _ = c.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = c.Initialize(ctx, protocol.InitializeParams{ProtocolVersion: protocol.ProtocolVersion})
	res, err := c.CallTool(ctx, "echo", map[string]any{"text": "hi"})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Text != "echo: hi" {
		t.Errorf("content: %+v", res.Content)
	}
	select {
	case got := <-srv.calls:
		if got.name != "echo" || got.args["text"] != "hi" {
			t.Errorf("server saw: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("server didn't observe the call")
	}
}

func TestClient_ContextCancelReturnsError(t *testing.T) {
	// Server reads but never responds, so the client write doesn't
	// block but the wait for the response does.
	serverReads, clientWrites := io.Pipe()
	clientReads, _ := io.Pipe()
	go func() { _, _ = io.Copy(io.Discard, serverReads) }()
	c := NewClient(clientWrites, clientReads, nil, Config{})
	t.Cleanup(func() { _ = c.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := c.Call(ctx, "any", nil)
	if err == nil {
		t.Fatal("expected error from cancelled context")
	}
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context error, got: %v", err)
	}
}

func TestClient_ConcurrentCallsAreMultiplexed(t *testing.T) {
	serverReads, clientWrites := io.Pipe()
	clientReads, serverWrites := io.Pipe()
	srv := newStubServer(serverReads, serverWrites)
	srv.tools = []protocol.Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}
	go srv.run()

	c := NewClient(clientWrites, clientReads, nil, Config{})
	t.Cleanup(func() { _ = c.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = c.Initialize(ctx, protocol.InitializeParams{ProtocolVersion: protocol.ProtocolVersion})

	const N = 8
	results := make(chan string, N)
	for i := 0; i < N; i++ {
		i := i
		go func() {
			res, err := c.CallTool(ctx, "echo", map[string]any{"text": string(rune('A' + i))})
			if err != nil {
				results <- "err:" + err.Error()
				return
			}
			results <- res.Content[0].Text
		}()
	}
	got := map[string]bool{}
	for i := 0; i < N; i++ {
		select {
		case s := <-results:
			got[s] = true
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out collecting results; got %d", i)
		}
	}
	if len(got) != N {
		t.Errorf("expected %d distinct results, got %d: %v", N, len(got), got)
	}
}
