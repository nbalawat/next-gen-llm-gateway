package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/adapters/anthropic"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/protocol"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/upstream/stdio"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/tenant"
)

// samplingStub is a protocol speaker that initiates a sampling request
// on the server-to-client side as soon as the client connects, then
// waits for the response. It also handles inbound initialize so the
// stdio.Client's Initialize() roundtrip works.
type samplingStub struct {
	mu             sync.Mutex
	samplingResult *protocol.Message
	samplingErr    *protocol.Message
	nextID         int64
}

func (s *samplingStub) handle(line []byte, out io.Writer) {
	var msg protocol.Message
	if err := json.Unmarshal(line, &msg); err != nil {
		return
	}
	if msg.IsRequest() {
		switch msg.Method {
		case protocol.MethodInitialize:
			resp, _ := protocol.NewResultResponse(msg.ID, protocol.InitializeResult{
				ProtocolVersion: protocol.ProtocolVersion,
				Capabilities:    protocol.ServerCapabilities{Tools: &protocol.ToolsCapability{}},
				ServerInfo:      protocol.Implementation{Name: "samplingstub"},
			})
			s.write(out, &resp)
		case protocol.MethodToolsList:
			resp, _ := protocol.NewResultResponse(msg.ID, protocol.ToolsListResult{})
			s.write(out, &resp)
		default:
			e := protocol.NewErrorResponse(msg.ID, protocol.CodeMethodNotFound, "no", nil)
			s.write(out, &e)
		}
		return
	}
	// Response to a server-initiated request (our sampling call).
	if msg.IsResponse() {
		s.mu.Lock()
		if msg.Error != nil {
			s.samplingErr = &msg
		} else {
			s.samplingResult = &msg
		}
		s.mu.Unlock()
	}
}

func (s *samplingStub) write(out io.Writer, msg *protocol.Message) {
	b, _ := json.Marshal(msg)
	_, _ = out.Write(append(b, '\n'))
}

func (s *samplingStub) initiateSampling(out io.Writer, sysPrompt, userText string) string {
	id := atomic.AddInt64(&s.nextID, 1)
	idRaw, _ := json.Marshal(id)
	req, _ := protocol.NewRequest(idRaw, protocol.MethodSamplingCreateMessage, samplingParams{
		Messages: []samplingMessage{
			{Role: "user", Content: samplingContent{Type: "text", Text: userText}},
		},
		SystemPrompt: sysPrompt,
		MaxTokens:    256,
		ModelPreferences: &modelPreferences{
			Hints: []modelHint{{Name: "fast-chat"}},
		},
	})
	b, _ := json.Marshal(&req)
	_, _ = out.Write(append(b, '\n'))
	return string(idRaw)
}

func (s *samplingStub) result() *protocol.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.samplingResult
}

func (s *samplingStub) errResult() *protocol.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.samplingErr
}

// newSamplingStubClient wires a real stdio.Client to a samplingStub
// over io.Pipe.
func newSamplingStubClient(t *testing.T) (*stdio.Client, *samplingStub, io.WriteCloser, io.WriteCloser) {
	t.Helper()
	stub := &samplingStub{}
	serverReads, clientWrites := io.Pipe()
	clientReads, serverWrites := io.Pipe()

	go func() {
		defer func() { _ = serverWrites.Close() }()
		reader := bufio.NewReader(serverReads)
		for {
			line, err := reader.ReadBytes('\n')
			if len(line) > 0 {
				stub.handle(line, serverWrites)
			}
			if err != nil {
				return
			}
		}
	}()

	c := stdio.NewClient(clientWrites, clientReads, nil, stdio.Config{})
	t.Cleanup(func() { _ = c.Close() })
	return c, stub, serverWrites, clientWrites
}

// stubLLMDispatcher is a real anthropic.Adapter pointed at an
// httptest.Server. It plays the role of the LLM gateway router for the
// purpose of testing the sampling interceptor.
func stubLLMDispatcher(t *testing.T, replyText string) SamplingDispatcher {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body, _ := json.Marshal(map[string]any{
			"id":          "msg_t",
			"type":        "message",
			"role":        "assistant",
			"model":       "m",
			"content":     []map[string]any{{"type": "text", "text": replyText}},
			"stop_reason": "end_turn",
			"usage":       map[string]int{"input_tokens": 1, "output_tokens": 1},
		})
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return &adapterAsDispatcher{adapter: anthropic.New(anthropic.Config{
		APIKey:       "test",
		BaseURL:      srv.URL,
		ProviderName: "test-anthropic",
		DefaultCaps:  ir.NewCapabilitySet(ir.CapStreaming, ir.CapTools, ir.CapVision),
	})}
}

// adapterAsDispatcher adapts adapters.Provider's Invoke to the
// SamplingDispatcher interface.
type adapterAsDispatcher struct {
	adapter *anthropic.Adapter
}

func (a *adapterAsDispatcher) Invoke(ctx context.Context, req *ir.Request) (*ir.Response, error) {
	return a.adapter.Invoke(ctx, req)
}

func TestSampling_DispatchesAndReturnsToUpstream(t *testing.T) {
	c, stub, serverWrites, _ := newSamplingStubClient(t)

	// Bootstrap.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := c.Initialize(ctx, protocol.InitializeParams{ProtocolVersion: protocol.ProtocolVersion}); err != nil {
		t.Fatalf("init: %v", err)
	}

	disp := stubLLMDispatcher(t, "the answer is 42")
	interceptor := NewSamplingInterceptor(disp, nil)
	interceptor.ActorByServer = func(_ string) (tenant.Actor, bool) {
		return tenant.Actor{Tenant: "acme", User: tenant.User{ID: "u-1"}}, true
	}
	interceptor.Watch("pg", c)
	t.Cleanup(interceptor.CloseAll)

	// Now the stub initiates a sampling request.
	_ = stub.initiateSampling(serverWrites, "be terse", "what is 6 times 7?")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if stub.result() != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	res := stub.result()
	if res == nil {
		if err := stub.errResult(); err != nil {
			t.Fatalf("sampling returned error: %s", err.Error.Message)
		}
		t.Fatal("no sampling response observed")
	}
	var got samplingResult
	if err := json.Unmarshal(res.Result, &got); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if got.Content.Text != "the answer is 42" {
		t.Errorf("sampling content: %+v", got.Content)
	}
	if got.Role != "assistant" {
		t.Errorf("sampling role: %q", got.Role)
	}
	if got.StopReason != "endTurn" {
		t.Errorf("sampling stop_reason: %q", got.StopReason)
	}
}

func TestSampling_DeniedWhenNoActor(t *testing.T) {
	c, stub, serverWrites, _ := newSamplingStubClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = c.Initialize(ctx, protocol.InitializeParams{ProtocolVersion: protocol.ProtocolVersion})

	disp := stubLLMDispatcher(t, "should not reach")
	interceptor := NewSamplingInterceptor(disp, nil)
	// No ActorByServer set => sampling is denied.
	interceptor.Watch("pg", c)
	t.Cleanup(interceptor.CloseAll)

	_ = stub.initiateSampling(serverWrites, "", "anything")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if stub.errResult() != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	got := stub.errResult()
	if got == nil {
		t.Fatal("expected error response on missing actor")
	}
	if got.Error == nil || !strings.Contains(got.Error.Message, "no actor") {
		t.Errorf("error: %+v", got.Error)
	}
}

func TestSampling_DispatcherErrorPropagates(t *testing.T) {
	c, stub, serverWrites, _ := newSamplingStubClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = c.Initialize(ctx, protocol.InitializeParams{ProtocolVersion: protocol.ProtocolVersion})

	disp := &failingDispatcher{}
	interceptor := NewSamplingInterceptor(disp, nil)
	interceptor.ActorByServer = func(_ string) (tenant.Actor, bool) {
		return tenant.Actor{Tenant: "acme"}, true
	}
	interceptor.Watch("pg", c)
	t.Cleanup(interceptor.CloseAll)

	_ = stub.initiateSampling(serverWrites, "", "x")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if stub.errResult() != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	got := stub.errResult()
	if got == nil {
		t.Fatal("expected error response")
	}
	if got.Error == nil || !strings.Contains(got.Error.Message, "boom") {
		t.Errorf("error: %+v", got.Error)
	}
}

type failingDispatcher struct{}

func (f *failingDispatcher) Invoke(_ context.Context, _ *ir.Request) (*ir.Response, error) {
	return nil, fmt.Errorf("boom")
}
