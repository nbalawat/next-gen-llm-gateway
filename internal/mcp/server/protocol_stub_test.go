package server

import (
	"bufio"
	"encoding/json"
	"io"
	"sync"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/protocol"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/upstream/stdio"
)

// protocolStub is an in-process MCP server that speaks the real
// JSON-RPC + MCP protocol over io.Pipe. It is paired with a real
// stdio.Client in tests so the dispatcher and HTTP handler are
// exercised against the real wire format and real client code path.
//
// It replaces what would otherwise be a mocked UpstreamClient: every
// byte that crosses the boundary is real protocol, not a method-call
// stub.
type protocolStub struct {
	tools []protocol.Tool

	mu    sync.Mutex
	calls []callRecord
}

type callRecord struct {
	Name string
	Args map[string]any
}

// Calls returns a snapshot of observed tools/call invocations.
func (s *protocolStub) Calls() []callRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]callRecord, len(s.calls))
	copy(out, s.calls)
	return out
}

func (s *protocolStub) handle(msg *protocol.Message, out io.Writer) {
	if msg.IsNotification() {
		return
	}
	var resp protocol.Message
	switch msg.Method {
	case protocol.MethodInitialize:
		resp, _ = protocol.NewResultResponse(msg.ID, protocol.InitializeResult{
			ProtocolVersion: protocol.ProtocolVersion,
			Capabilities:    protocol.ServerCapabilities{Tools: &protocol.ToolsCapability{}},
			ServerInfo:      protocol.Implementation{Name: "test-stub", Version: "0.0.1"},
		})
	case protocol.MethodToolsList:
		resp, _ = protocol.NewResultResponse(msg.ID, protocol.ToolsListResult{Tools: s.tools})
	case protocol.MethodToolsCall:
		var p protocol.ToolCallParams
		_ = json.Unmarshal(msg.Params, &p)
		s.mu.Lock()
		s.calls = append(s.calls, callRecord{Name: p.Name, Args: p.Arguments})
		s.mu.Unlock()
		var text string
		if p.Name == "echo" {
			if t, ok := p.Arguments["text"].(string); ok {
				text = "echo: " + t
			}
		}
		if text == "" {
			text = "ok:" + p.Name
		}
		resp, _ = protocol.NewResultResponse(msg.ID, protocol.ToolCallResult{
			Content: []protocol.ToolContent{{Type: "text", Text: text}},
		})
	default:
		resp = protocol.NewErrorResponse(msg.ID, protocol.CodeMethodNotFound, "unknown method "+msg.Method, nil)
	}
	b, _ := json.Marshal(resp)
	_, _ = out.Write(append(b, '\n'))
}

// newStubBackedUpstream constructs a real stdio.Client whose remote end
// is a goroutine running this protocol stub over io.Pipe. The returned
// stdio.Client is what tests register in the Dispatcher.Clients map.
func newStubBackedUpstream(t *testing.T, tools []protocol.Tool) (*stdio.Client, *protocolStub) {
	t.Helper()
	stub := &protocolStub{tools: tools}
	serverReads, clientWrites := io.Pipe()
	clientReads, serverWrites := io.Pipe()

	go func() {
		defer func() { _ = serverWrites.Close() }()
		reader := bufio.NewReader(serverReads)
		for {
			line, err := reader.ReadBytes('\n')
			if len(line) > 0 {
				var msg protocol.Message
				if jerr := json.Unmarshal(line, &msg); jerr == nil {
					stub.handle(&msg, serverWrites)
				}
			}
			if err != nil {
				return
			}
		}
	}()

	c := stdio.NewClient(clientWrites, clientReads, nil, stdio.Config{})
	t.Cleanup(func() { _ = c.Close() })
	return c, stub
}
