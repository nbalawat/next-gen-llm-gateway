package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/adapters/anthropic"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/registry"
)

// ---- httptest-driven real adapters ----
//
// Every test below uses a real anthropic.Adapter pointed at a real
// httptest.Server speaking real Anthropic Messages wire format. The
// servers' canned-response behavior is configurable; nothing is mocked.

type anthropicServerOpts struct {
	replyText             string
	streamLatencyPerFrame time.Duration
	statusCode            int
	errorBody             string
}

type anthropicServerOpt func(*anthropicServerOpts)

func withReply(text string) anthropicServerOpt {
	return func(o *anthropicServerOpts) { o.replyText = text }
}
func withStreamLatency(d time.Duration) anthropicServerOpt {
	return func(o *anthropicServerOpts) { o.streamLatencyPerFrame = d }
}
func withStatus(code int, body string) anthropicServerOpt {
	return func(o *anthropicServerOpts) { o.statusCode = code; o.errorBody = body }
}

func newAnthropicServer(t *testing.T, opts ...anthropicServerOpt) string {
	t.Helper()
	o := &anthropicServerOpts{replyText: "ok", statusCode: http.StatusOK}
	for _, fn := range opts {
		fn(o)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if o.statusCode/100 != 2 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(o.statusCode)
			if o.errorBody != "" {
				_, _ = w.Write([]byte(o.errorBody))
			}
			return
		}
		stream := strings.Contains(string(body), `"stream":true`)
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			emit := func(name, payload string) {
				_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, payload)
				if flusher != nil {
					flusher.Flush()
				}
			}
			emit("message_start", `{"type":"message_start","message":{"id":"msg_test","model":"m","role":"assistant","content":[],"usage":{"input_tokens":1,"output_tokens":0}}}`)
			emit("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
			for _, ch := range o.replyText {
				if o.streamLatencyPerFrame > 0 {
					time.Sleep(o.streamLatencyPerFrame)
				}
				payload, _ := json.Marshal(map[string]any{
					"type":  "content_block_delta",
					"index": 0,
					"delta": map[string]any{"type": "text_delta", "text": string(ch)},
				})
				emit("content_block_delta", string(payload))
			}
			emit("content_block_stop", `{"type":"content_block_stop","index":0}`)
			emit("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`)
			emit("message_stop", `{"type":"message_stop"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		body2, _ := json.Marshal(map[string]any{
			"id":          "msg_test",
			"type":        "message",
			"role":        "assistant",
			"model":       "m",
			"content":     []map[string]any{{"type": "text", "text": o.replyText}},
			"stop_reason": "end_turn",
			"usage":       map[string]int{"input_tokens": 1, "output_tokens": 1},
		})
		_, _ = w.Write(body2)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// realAnthropicProvider wires a real anthropic.Adapter against a real
// httptest.Server.
func realAnthropicProvider(t *testing.T, name string, caps ir.CapabilitySet, opts ...anthropicServerOpt) *anthropic.Adapter {
	t.Helper()
	url := newAnthropicServer(t, opts...)
	cfg := anthropic.Config{
		APIKey:       "test-key",
		BaseURL:      url,
		ProviderName: name,
	}
	if caps != nil {
		cfg.DefaultCaps = caps
	} else {
		cfg.DefaultCaps = ir.NewCapabilitySet(ir.CapStreaming, ir.CapTools)
	}
	return anthropic.New(cfg)
}

// realProviderReturning429 is shorthand for an adapter pointed at a
// server that always responds 429. The router classifies the
// resulting anthropic.APIError as retryable and fails over.
func realProviderReturning429(t *testing.T, name string) *anthropic.Adapter {
	t.Helper()
	return realAnthropicProvider(t, name, nil, withStatus(http.StatusTooManyRequests, `{"error":{"type":"rate_limit_error","message":"slow down"}}`))
}

// realProviderReturning400 builds an adapter that always responds 400.
// The router classifies the anthropic.APIError as non-retryable.
func realProviderReturning400(t *testing.T, name string) *anthropic.Adapter {
	t.Helper()
	return realAnthropicProvider(t, name, nil, withStatus(http.StatusBadRequest, `{"error":{"type":"invalid_request_error","message":"nope"}}`))
}

// ---- tests ----

func TestRouter_InvokeFallsOverOn429(t *testing.T) {
	reg := registry.NewMemoryRegistry()
	reg.Add(registry.ModelEntry{
		Alias: "tier-1",
		Resolutions: []registry.Resolution{
			{Provider: "down", Model: "x"},
			{Provider: "up", Model: "y"},
		},
	})
	down := realProviderReturning429(t, "down")
	up := realAnthropicProvider(t, "up", nil, withReply("ok from up"))

	r := New(reg, down, up)
	resp, err := r.Invoke(context.Background(), &ir.Request{
		Model:    "tier-1",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if tb := resp.Content[0].(*ir.TextBlock); tb.Text != "ok from up" {
		t.Errorf("expected response from second provider, got %q", tb.Text)
	}
}

func TestRouter_InvokeStopsOnNonRetryableError(t *testing.T) {
	reg := registry.NewMemoryRegistry()
	reg.Add(registry.ModelEntry{
		Alias: "tier-1",
		Resolutions: []registry.Resolution{
			{Provider: "bad", Model: "x"},
			{Provider: "good", Model: "y"},
		},
	})
	bad := realProviderReturning400(t, "bad")
	good := realAnthropicProvider(t, "good", nil, withReply("should not reach"))

	r := New(reg, bad, good)
	_, err := r.Invoke(context.Background(), &ir.Request{
		Model:    "tier-1",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	if err == nil {
		t.Fatal("expected non-retryable failure")
	}
}

func TestRouter_InvokeRefusesOnCapabilityMismatch(t *testing.T) {
	reg := registry.NewMemoryRegistry()
	reg.Add(registry.ModelEntry{
		Alias: "vision-needed",
		Resolutions: []registry.Resolution{
			{Provider: "text-only", Model: "x"},
		},
	})
	textOnly := realAnthropicProvider(t, "text-only", ir.NewCapabilitySet(ir.CapStreaming), withReply("n/a"))
	r := New(reg, textOnly)
	_, err := r.Invoke(context.Background(), &ir.Request{
		Model:        "vision-needed",
		Capabilities: ir.NewCapabilitySet(ir.CapVision),
		Messages:     ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	var mm *ir.CapabilityMismatch
	if !errors.As(err, &mm) {
		t.Fatalf("expected CapabilityMismatch, got %T: %v", err, err)
	}
	if mm.Provider != "text-only" {
		t.Errorf("provider: %q", mm.Provider)
	}
}

func TestRouter_InvokeFailsOverPastCapabilityGap(t *testing.T) {
	reg := registry.NewMemoryRegistry()
	reg.Add(registry.ModelEntry{
		Alias: "smart",
		Resolutions: []registry.Resolution{
			{Provider: "text-only", Model: "x"},
			{Provider: "vision-ok", Model: "y"},
		},
	})
	textOnly := realAnthropicProvider(t, "text-only", ir.NewCapabilitySet(ir.CapStreaming))
	visionOK := realAnthropicProvider(t, "vision-ok", ir.NewCapabilitySet(ir.CapStreaming, ir.CapVision), withReply("from vision provider"))

	r := New(reg, textOnly, visionOK)
	resp, err := r.Invoke(context.Background(), &ir.Request{
		Model:        "smart",
		Capabilities: ir.NewCapabilitySet(ir.CapVision),
		Messages:     ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if tb := resp.Content[0].(*ir.TextBlock); tb.Text != "from vision provider" {
		t.Errorf("got %q", tb.Text)
	}
}

func TestRouter_Stream_CommitsOnFirstBlockDelta(t *testing.T) {
	reg := registry.NewMemoryRegistry()
	reg.Add(registry.ModelEntry{
		Alias:       "alpha",
		Resolutions: []registry.Resolution{{Provider: "good", Model: "g"}},
	})
	good := realAnthropicProvider(t, "good", nil, withReply("Hi"))
	r := New(reg, good)
	r.SetTTFTBudget(2 * time.Second)

	ch, err := r.Stream(context.Background(), &ir.Request{
		Model:    "alpha",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var events []ir.EventKind
	for ev := range ch {
		events = append(events, ev.EventKind())
	}
	if len(events) < 5 {
		t.Fatalf("expected a full canonical sequence; got %v", events)
	}
	if events[0] != ir.EventMessageStart {
		t.Errorf("first event: %q", events[0])
	}
}

func TestRouter_Stream_FailsOverOnPreStreamError(t *testing.T) {
	reg := registry.NewMemoryRegistry()
	reg.Add(registry.ModelEntry{
		Alias: "alpha",
		Resolutions: []registry.Resolution{
			{Provider: "down", Model: "x"},
			{Provider: "up", Model: "y"},
		},
	})
	down := realProviderReturning429(t, "down")
	up := realAnthropicProvider(t, "up", nil, withReply("Hi"))

	r := New(reg, down, up)
	ch, err := r.Stream(context.Background(), &ir.Request{
		Model:    "alpha",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var sawStart bool
	for ev := range ch {
		if ev.EventKind() == ir.EventMessageStart {
			sawStart = true
		}
	}
	if !sawStart {
		t.Fatal("expected eventual success from second provider")
	}
}

func TestRouter_Stream_TTFTTimeoutFailover(t *testing.T) {
	reg := registry.NewMemoryRegistry()
	reg.Add(registry.ModelEntry{
		Alias: "alpha",
		Resolutions: []registry.Resolution{
			{Provider: "slow", Model: "x"},
			{Provider: "fast", Model: "y"},
		},
	})
	slow := realAnthropicProvider(t, "slow", nil, withReply("tooslow"), withStreamLatency(300*time.Millisecond))
	fast := realAnthropicProvider(t, "fast", nil, withReply("fast"))

	r := New(reg, slow, fast)
	r.SetTTFTBudget(150 * time.Millisecond)

	ch, err := r.Stream(context.Background(), &ir.Request{
		Model:    "alpha",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var text string
	for ev := range ch {
		if d, ok := ev.(*ir.BlockDeltaEvt); ok {
			if td, ok := d.Delta.(*ir.TextDelta); ok {
				text += td.Text
			}
		}
	}
	if text != "fast" {
		t.Errorf("expected 'fast' provider to win after TTFT failover; got %q", text)
	}
}

func TestRouter_Stream_AllExhaustedEmitsErrorEvt(t *testing.T) {
	reg := registry.NewMemoryRegistry()
	reg.Add(registry.ModelEntry{
		Alias: "doomed",
		Resolutions: []registry.Resolution{
			{Provider: "down1", Model: "x"},
			{Provider: "down2", Model: "y"},
		},
	})
	d1 := realProviderReturning429(t, "down1")
	d2 := realProviderReturning429(t, "down2")
	r := New(reg, d1, d2)
	ch, err := r.Stream(context.Background(), &ir.Request{
		Model:    "doomed",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var sawErr bool
	for ev := range ch {
		if _, ok := ev.(*ir.ErrorEvt); ok {
			sawErr = true
		}
	}
	if !sawErr {
		t.Fatal("expected ErrorEvt after all resolutions exhausted")
	}
}

func TestIsRetryable_Classification(t *testing.T) {
	// Use real anthropic.APIError instances (which implement
	// adapters.HTTPStatusError) to exercise the classifier exactly as
	// it sees errors from production adapters.
	cases := []struct {
		err  error
		want bool
	}{
		{&anthropic.APIError{StatusCode: 500}, true},
		{&anthropic.APIError{StatusCode: 502}, true},
		{&anthropic.APIError{StatusCode: 429}, true},
		{&anthropic.APIError{StatusCode: 408}, true},
		{&anthropic.APIError{StatusCode: 400}, false},
		{&anthropic.APIError{StatusCode: 401}, false},
		{&anthropic.APIError{StatusCode: 404}, false},
		{nil, false},
	}
	for _, c := range cases {
		if got := isRetryable(c.err); got != c.want {
			t.Errorf("isRetryable(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}
