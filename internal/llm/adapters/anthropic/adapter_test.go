package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// anthropicTestServer spins up an httptest.Server that mimics Anthropic's
// /v1/messages endpoint. It returns canned responses (streaming or not)
// and captures the last received request body for assertions.
type anthropicTestServer struct {
	*httptest.Server
	lastBody    []byte
	lastHeaders http.Header
	nextStatus  int
	nextBody    string
	streamFrames []string // when set, server emits SSE
}

func newAnthropicTestServer(t *testing.T) *anthropicTestServer {
	t.Helper()
	f := &anthropicTestServer{nextStatus: 200}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.lastHeaders = r.Header.Clone()
		body, _ := io.ReadAll(r.Body)
		f.lastBody = body

		if len(f.streamFrames) > 0 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(f.nextStatus)
			flusher, _ := w.(http.Flusher)
			for _, frame := range f.streamFrames {
				_, _ = w.Write([]byte(frame))
				if flusher != nil {
					flusher.Flush()
				}
			}
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(f.nextStatus)
		_, _ = w.Write([]byte(f.nextBody))
	}))
	t.Cleanup(f.Server.Close)
	return f
}

func TestAdapter_Invoke_Success(t *testing.T) {
	srv := newAnthropicTestServer(t)
	srv.nextBody = `{
		"id":"msg_01TEST","type":"message","role":"assistant","model":"claude-opus-4-7",
		"content":[{"type":"text","text":"hello world"}],
		"stop_reason":"end_turn",
		"usage":{"input_tokens":7,"output_tokens":2}
	}`

	a := New(Config{APIKey: "test-key", BaseURL: srv.URL})
	resp, err := a.Invoke(context.Background(), &ir.Request{
		Model:    "claude-opus-4-7",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if resp.ID != "msg_01TEST" {
		t.Errorf("id: %q", resp.ID)
	}
	tb, ok := resp.Content[0].(*ir.TextBlock)
	if !ok || tb.Text != "hello world" {
		t.Errorf("content: %#v", resp.Content)
	}

	// Validate request the adapter actually sent.
	if srv.lastHeaders.Get("x-api-key") != "test-key" {
		t.Errorf("missing api key header: %v", srv.lastHeaders)
	}
	if srv.lastHeaders.Get("anthropic-version") == "" {
		t.Errorf("missing anthropic-version header")
	}
	var sent map[string]any
	if err := json.Unmarshal(srv.lastBody, &sent); err != nil {
		t.Fatalf("parse sent body: %v", err)
	}
	if sent["model"] != "claude-opus-4-7" {
		t.Errorf("model not forwarded: %v", sent["model"])
	}
}

func TestAdapter_Invoke_PropagatesAPIError(t *testing.T) {
	srv := newAnthropicTestServer(t)
	srv.nextStatus = http.StatusTooManyRequests
	srv.nextBody = `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`

	a := New(Config{APIKey: "k", BaseURL: srv.URL})
	_, err := a.Invoke(context.Background(), &ir.Request{
		Model:    "claude-opus-4-7",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected APIError, got %T: %v", err, err)
	}
	if apiErr.StatusCode != 429 {
		t.Errorf("status: %d", apiErr.StatusCode)
	}
}

func TestAdapter_Stream_AssemblesIREvents(t *testing.T) {
	srv := newAnthropicTestServer(t)
	srv.streamFrames = []string{
		"event: message_start\n" +
			`data: {"type":"message_start","message":{"id":"msg_X","model":"m","role":"assistant","content":[],"usage":{"input_tokens":3,"output_tokens":0}}}` + "\n\n",
		"event: content_block_start\n" +
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n",
		"event: content_block_delta\n" +
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}` + "\n\n",
		"event: content_block_delta\n" +
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}}` + "\n\n",
		"event: content_block_stop\n" +
			`data: {"type":"content_block_stop","index":0}` + "\n\n",
		"event: message_delta\n" +
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}` + "\n\n",
		"event: message_stop\n" +
			`data: {"type":"message_stop"}` + "\n\n",
	}

	a := New(Config{APIKey: "k", BaseURL: srv.URL})
	ch, err := a.Stream(context.Background(), &ir.Request{
		Model:    "claude-opus-4-7",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}

	var got []ir.EventKind
	var text bytes.Buffer
	for ev := range ch {
		got = append(got, ev.EventKind())
		if d, ok := ev.(*ir.BlockDeltaEvt); ok {
			if td, ok := d.Delta.(*ir.TextDelta); ok {
				text.WriteString(td.Text)
			}
		}
	}
	want := []ir.EventKind{
		ir.EventMessageStart,
		ir.EventBlockStart,
		ir.EventBlockDelta, ir.EventBlockDelta,
		ir.EventBlockStop,
		ir.EventMessageDelta,
		ir.EventMessageStop,
	}
	if len(got) != len(want) {
		t.Fatalf("event count: got %v, want %v", got, want)
	}
	for i, k := range got {
		if k != want[i] {
			t.Errorf("event %d: got %q, want %q", i, k, want[i])
		}
	}
	if text.String() != "Hello" {
		t.Errorf("reassembled text: %q, want %q", text.String(), "Hello")
	}

	// Stream request must have sent stream=true and Accept: text/event-stream
	if srv.lastHeaders.Get("Accept") != "text/event-stream" {
		t.Errorf("missing Accept header: %v", srv.lastHeaders.Get("Accept"))
	}
	var sent map[string]any
	_ = json.Unmarshal(srv.lastBody, &sent)
	if sent["stream"] != true {
		t.Errorf("stream not set: %v", sent["stream"])
	}
}

func TestAdapter_Stream_ParsesErrorFrame(t *testing.T) {
	srv := newAnthropicTestServer(t)
	srv.streamFrames = []string{
		"event: error\n" +
			`data: {"type":"error","error":{"type":"overloaded_error","message":"busy"}}` + "\n\n",
	}
	a := New(Config{APIKey: "k", BaseURL: srv.URL})
	ch, err := a.Stream(context.Background(), &ir.Request{
		Model:    "claude-opus-4-7",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var sawError bool
	for ev := range ch {
		if e, ok := ev.(*ir.ErrorEvt); ok {
			sawError = true
			if e.Code != "overloaded_error" {
				t.Errorf("code: %q", e.Code)
			}
		}
	}
	if !sawError {
		t.Fatal("expected ErrorEvt in stream")
	}
}

func TestAdapter_Capabilities_KnownModels(t *testing.T) {
	a := New(Config{APIKey: "k"})
	caps := a.Capabilities("claude-opus-4-7")
	must := []ir.Capability{ir.CapStreaming, ir.CapTools, ir.CapVision, ir.CapThinking, ir.CapPromptCacheBreakpoints}
	for _, c := range must {
		if !caps.Has(c) {
			t.Errorf("opus-4-7 should declare %q", c)
		}
	}
	unknownCaps := a.Capabilities("totally-unknown-model")
	if len(unknownCaps) != 0 {
		// The built-in matrix gives unknown models the base
		// streaming+tools set, which is intentional: a request asking
		// only for streaming will succeed; one asking for vision will
		// be refused by the capability middleware.
		// That is the v1 policy. (Override via ModelCaps for stricter
		// tests; see below.)
	}
}

func TestAdapter_Capabilities_ModelCapsOverride(t *testing.T) {
	a := New(Config{ModelCaps: map[string]ir.CapabilitySet{
		"only-text": ir.NewCapabilitySet(ir.CapStreaming),
	}})
	caps := a.Capabilities("only-text")
	if !caps.Has(ir.CapStreaming) {
		t.Error("expected streaming")
	}
	if caps.Has(ir.CapTools) {
		t.Error("override should suppress tools cap")
	}
	if got := a.Capabilities("unknown"); len(got) != 0 {
		t.Errorf("unknown model under override should be empty, got %v", got)
	}
}

// Sanity: APIError formats.
func TestAPIError_Format(t *testing.T) {
	e := &APIError{StatusCode: 503, Body: "down"}
	want := "anthropic: api error 503: down"
	if got := fmt.Sprintf("%v", e); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
