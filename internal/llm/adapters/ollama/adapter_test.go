package ollama

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

func TestAdapter_Name(t *testing.T) {
	a := New(Config{})
	if a.Name() != "ollama" {
		t.Errorf("name: %q", a.Name())
	}
}

func TestAdapter_Capabilities_Heuristics(t *testing.T) {
	a := New(Config{})
	caps := a.Capabilities("llava:13b")
	if !caps.Has(ir.CapVision) {
		t.Error("llava should declare vision")
	}
	if !caps.Has(ir.CapStreaming) {
		t.Error("llava should declare streaming")
	}
	textOnly := a.Capabilities("llama3.1:8b")
	if textOnly.Has(ir.CapVision) {
		t.Error("llama3.1 should not declare vision")
	}
}

func TestAdapter_Capabilities_RegistryOverride(t *testing.T) {
	a := New(Config{ModelCaps: map[string]ir.CapabilitySet{
		"pinned-model": ir.NewCapabilitySet(ir.CapStreaming),
	}})
	c := a.Capabilities("pinned-model")
	if !c.Has(ir.CapStreaming) || c.Has(ir.CapTools) {
		t.Errorf("registry override not honored: %v", c)
	}
}

// TestAdapter_Invoke_AgainstOpenAICompat verifies the adapter actually
// produces an OpenAI Chat Completions request and parses its response.
// Uses httptest to emulate the Ollama OpenAI-compat endpoint.
func TestAdapter_Invoke_AgainstOpenAICompat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"model":"llama3.1"`) {
			t.Errorf("expected model llama3.1 in body: %s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"ollama-1","object":"chat.completion","model":"llama3.1",
			"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}
		}`))
	}))
	t.Cleanup(srv.Close)

	a := New(Config{BaseURL: srv.URL})
	resp, err := a.Invoke(context.Background(), &ir.Request{
		Model:    "llama3.1",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	})
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if resp.ID != "ollama-1" {
		t.Errorf("id: %q", resp.ID)
	}
	tb, ok := resp.Content[0].(*ir.TextBlock)
	if !ok || tb.Text != "hello" {
		t.Errorf("content: %#v", resp.Content[0])
	}
}

// TestLive_Ollama hits a real local Ollama if OLLAMA_HOST is set.
// CI doesn't set it; running locally with `ollama serve` does.
func TestLive_Ollama(t *testing.T) {
	host := os.Getenv("OLLAMA_HOST")
	if host == "" {
		t.Skip("OLLAMA_HOST not set; skipping live test")
	}
	model := os.Getenv("OLLAMA_MODEL")
	if model == "" {
		model = "llama3.1"
	}
	a := New(Config{BaseURL: host})
	resp, err := a.Invoke(context.Background(), &ir.Request{
		Model:    model,
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "Say only the word: OK.")},
	})
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if len(resp.Content) == 0 {
		t.Fatal("no content in response")
	}
	tb, ok := resp.Content[0].(*ir.TextBlock)
	if !ok || tb.Text == "" {
		t.Errorf("expected text content, got %#v", resp.Content[0])
	}
}
