package gemini

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

func TestAdapter_Invoke_Roundtrip(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models/gemini-2.5-pro:generateContent" {
			t.Errorf("path: %q", r.URL.Path)
		}
		if r.Header.Get("x-goog-api-key") != "test-key" {
			t.Errorf("api key header: %q", r.Header.Get("x-goog-api-key"))
		}
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates":[{"content":{"role":"model","parts":[{"text":"Hi back"}]},"finishReason":"STOP"}],
			"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":2,"totalTokenCount":4},
			"modelVersion":"gemini-2.5-pro-001"
		}`))
	}))
	t.Cleanup(srv.Close)

	a := New(Config{APIKey: "test-key", BaseURL: srv.URL})
	resp, err := a.Invoke(context.Background(), &ir.Request{
		Model:    "gemini-2.5-pro",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if tb := resp.Content[0].(*ir.TextBlock); tb.Text != "Hi back" {
		t.Errorf("text: %q", tb.Text)
	}
	if resp.Model != "gemini-2.5-pro-001" {
		t.Errorf("model passthrough: %q", resp.Model)
	}
}

func TestAdapter_Invoke_APIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":400,"message":"bad"}}`))
	}))
	t.Cleanup(srv.Close)

	a := New(Config{APIKey: "k", BaseURL: srv.URL})
	_, err := a.Invoke(context.Background(), &ir.Request{
		Model:    "gemini-2.5-pro",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected APIError, got %T: %v", err, err)
	}
	if apiErr.StatusCode != 400 {
		t.Errorf("status: %d", apiErr.StatusCode)
	}
}

func TestAdapter_Stream_HitsSSEPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path+"?"+r.URL.RawQuery, "streamGenerateContent") {
			t.Errorf("expected streamGenerateContent in %q?%q", r.URL.Path, r.URL.RawQuery)
		}
		if r.URL.RawQuery != "alt=sse" {
			t.Errorf("expected alt=sse query, got %q", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(strings.Join([]string{
			`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Hi"}]}}]}`, "",
			`data: {"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP"}]}`, "", "",
		}, "\n")))
	}))
	t.Cleanup(srv.Close)

	a := New(Config{APIKey: "k", BaseURL: srv.URL})
	ch, err := a.Stream(context.Background(), &ir.Request{
		Model:    "gemini-2.5-pro",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var text strings.Builder
	for ev := range ch {
		if d, ok := ev.(*ir.BlockDeltaEvt); ok {
			if td, ok := d.Delta.(*ir.TextDelta); ok {
				text.WriteString(td.Text)
			}
		}
	}
	if text.String() != "Hi" {
		t.Errorf("text: %q", text.String())
	}
}

// TestLive_Gemini is gated on GEMINI_API_KEY. Skipped in CI; runs locally.
func TestLive_Gemini(t *testing.T) {
	key := os.Getenv("GEMINI_API_KEY")
	if key == "" {
		t.Skip("GEMINI_API_KEY not set; skipping live test")
	}
	a := New(Config{APIKey: key})
	resp, err := a.Invoke(context.Background(), &ir.Request{
		Model:    "gemini-2.5-flash",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "Reply with the single word: OK")},
	})
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if len(resp.Content) == 0 {
		t.Fatal("no content")
	}
}
