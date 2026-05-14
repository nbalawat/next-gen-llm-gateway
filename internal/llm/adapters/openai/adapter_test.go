package openai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// openaiTestServer is an httptest server emulating /v1/chat/completions.
type openaiTestServer struct {
	*httptest.Server
	lastBody    []byte
	lastHeaders http.Header
	nextStatus  int
	nextBody    string
	streamData  string
}

func newOpenAITestServer(t *testing.T) *openaiTestServer {
	t.Helper()
	f := &openaiTestServer{nextStatus: 200}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.lastHeaders = r.Header.Clone()
		body, _ := io.ReadAll(r.Body)
		f.lastBody = body
		if f.streamData != "" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(f.nextStatus)
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte(f.streamData))
			if flusher != nil {
				flusher.Flush()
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

func TestAdapter_Invoke_Roundtrip(t *testing.T) {
	srv := newOpenAITestServer(t)
	srv.nextBody = `{
		"id":"chatcmpl-1","object":"chat.completion","model":"gpt-4o",
		"choices":[{"index":0,"message":{"role":"assistant","content":"hi back"},"finish_reason":"stop"}],
		"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}
	}`
	a := New(Config{APIKey: "sk-test", BaseURL: srv.URL})

	resp, err := a.Invoke(context.Background(), &ir.Request{
		Model:    "gpt-4o",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if resp.ID != "chatcmpl-1" {
		t.Errorf("id: %q", resp.ID)
	}
	if srv.lastHeaders.Get("Authorization") != "Bearer sk-test" {
		t.Errorf("auth header: %q", srv.lastHeaders.Get("Authorization"))
	}
	tb, ok := resp.Content[0].(*ir.TextBlock)
	if !ok || tb.Text != "hi back" {
		t.Errorf("content: %#v", resp.Content[0])
	}
}

func TestAdapter_Invoke_APIError(t *testing.T) {
	srv := newOpenAITestServer(t)
	srv.nextStatus = 429
	srv.nextBody = `{"error":{"message":"rate limited"}}`
	a := New(Config{APIKey: "k", BaseURL: srv.URL})
	_, err := a.Invoke(context.Background(), &ir.Request{
		Model:    "gpt-4o",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected APIError, got %T", err)
	}
	if apiErr.StatusCode != 429 {
		t.Errorf("status: %d", apiErr.StatusCode)
	}
}

func TestAdapter_Stream_Roundtrip(t *testing.T) {
	srv := newOpenAITestServer(t)
	srv.streamData = strings.Join([]string{
		`data: {"id":"X","model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`, "",
		`data: {"id":"X","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"Hi"},"finish_reason":null}]}`, "",
		`data: {"id":"X","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, "",
		`data: [DONE]`, "", "",
	}, "\n")

	a := New(Config{APIKey: "k", BaseURL: srv.URL})
	ch, err := a.Stream(context.Background(), &ir.Request{
		Model:    "gpt-4o",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var kinds []ir.EventKind
	for ev := range ch {
		kinds = append(kinds, ev.EventKind())
	}
	// Must include at least: message_start, block_start, block_delta, block_stop,
	// message_delta(stop), message_stop.
	expect := []ir.EventKind{
		ir.EventMessageStart, ir.EventBlockStart, ir.EventBlockDelta, ir.EventBlockStop,
		ir.EventMessageDelta, ir.EventMessageStop,
	}
	if !subsequence(kinds, expect) {
		t.Errorf("expected subsequence %v in %v", expect, kinds)
	}
}

func TestAdapter_Capabilities_DefaultMatrix(t *testing.T) {
	a := New(Config{})
	caps := a.Capabilities("gpt-4o")
	for _, c := range []ir.Capability{ir.CapStreaming, ir.CapTools, ir.CapVision} {
		if !caps.Has(c) {
			t.Errorf("gpt-4o should declare %q", c)
		}
	}
	o3caps := a.Capabilities("o3")
	if !o3caps.Has(ir.CapThinking) {
		t.Error("o3 should declare CapThinking")
	}
}

func subsequence(haystack, needle []ir.EventKind) bool {
	i, j := 0, 0
	for i < len(haystack) && j < len(needle) {
		if haystack[i] == needle[j] {
			j++
		}
		i++
	}
	return j == len(needle)
}
