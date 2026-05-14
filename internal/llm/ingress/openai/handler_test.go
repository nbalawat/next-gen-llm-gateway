package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	anthropicadapter "github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/adapters/anthropic"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/middleware/capability"
)

// realDispatcher wraps a real provider plus the capability check, so
// the OpenAI ingress is exercised end-to-end against a real adapter
// pointed at an httptest.Server speaking real Anthropic wire format.
// The IR cross-format translation (OpenAI on ingress -> IR -> Anthropic
// on egress -> response -> IR -> OpenAI on egress) is fully exercised.
type realDispatcher struct {
	a *anthropicadapter.Adapter
}

func (d *realDispatcher) Invoke(ctx context.Context, req *ir.Request) (*ir.Response, error) {
	if err := capability.Check(req, d.a); err != nil {
		return nil, err
	}
	return d.a.Invoke(ctx, req)
}

func (d *realDispatcher) Stream(ctx context.Context, req *ir.Request) (<-chan ir.Event, error) {
	if err := capability.Check(req, d.a); err != nil {
		return nil, err
	}
	return d.a.Stream(ctx, req)
}

func newAnthropicUpstream(t *testing.T, replyText string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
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
			emit("message_start", `{"type":"message_start","message":{"id":"msg_t","model":"m","role":"assistant","content":[],"usage":{"input_tokens":1,"output_tokens":0}}}`)
			emit("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
			for _, ch := range replyText {
				p, _ := json.Marshal(map[string]any{
					"type":  "content_block_delta",
					"index": 0,
					"delta": map[string]any{"type": "text_delta", "text": string(ch)},
				})
				emit("content_block_delta", string(p))
			}
			emit("content_block_stop", `{"type":"content_block_stop","index":0}`)
			emit("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`)
			emit("message_stop", `{"type":"message_stop"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		body2, _ := json.Marshal(map[string]any{
			"id":      "msg_test",
			"type":    "message",
			"role":    "assistant",
			"model":   "m",
			"content": []map[string]any{{"type": "text", "text": replyText}},
			"stop_reason": "end_turn",
			"usage":   map[string]int{"input_tokens": 1, "output_tokens": 1},
		})
		_, _ = w.Write(body2)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newIngressTestServer(t *testing.T, replyText string, caps ir.CapabilitySet) *httptest.Server {
	t.Helper()
	up := newAnthropicUpstream(t, replyText)
	cfg := anthropicadapter.Config{APIKey: "test", BaseURL: up.URL}
	if caps != nil {
		cfg.DefaultCaps = caps
	}
	a := anthropicadapter.New(cfg)
	h := NewHandler(&realDispatcher{a: a})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func TestHandler_NonStreaming(t *testing.T) {
	srv := newIngressTestServer(t, "echo", nil)

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	var got map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&got)
	if got["object"] != "chat.completion" {
		t.Errorf("object: %v", got["object"])
	}
	choices := got["choices"].([]any)
	msg := choices[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "echo" {
		t.Errorf("content: %v", msg["content"])
	}
	if choices[0].(map[string]any)["finish_reason"] != "stop" {
		t.Errorf("finish_reason: %v", choices[0].(map[string]any)["finish_reason"])
	}
}

func TestHandler_Streaming(t *testing.T) {
	srv := newIngressTestServer(t, "Hi", nil)

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Errorf("content-type: %q", resp.Header.Get("Content-Type"))
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 1<<14), 1<<20)
	var content bytes.Buffer
	var sawDone, sawFinish bool
	var sawRoleAssistant bool
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			sawDone = true
			continue
		}
		var c map[string]any
		_ = json.Unmarshal([]byte(data), &c)
		choices, _ := c["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice := choices[0].(map[string]any)
		delta := choice["delta"].(map[string]any)
		if r, ok := delta["role"].(string); ok && r == "assistant" {
			sawRoleAssistant = true
		}
		if s, ok := delta["content"].(string); ok {
			content.WriteString(s)
		}
		if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
			sawFinish = true
		}
	}
	if !sawRoleAssistant {
		t.Error("expected initial chunk with delta.role=assistant")
	}
	if content.String() != "Hi" {
		t.Errorf("reassembled content: %q", content.String())
	}
	if !sawFinish {
		t.Error("expected a chunk with finish_reason")
	}
	if !sawDone {
		t.Error("expected terminal [DONE]")
	}
}

func TestHandler_CapabilityMismatchReturns422(t *testing.T) {
	srv := newIngressTestServer(t, "x", ir.NewCapabilitySet(ir.CapStreaming))

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":[{"type":"text","text":"x"},{"type":"image_url","image_url":{"url":"https://x/y.png"}}]}]}`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
}

func TestHandler_RejectsBadJSON(t *testing.T) {
	srv := newIngressTestServer(t, "x", nil)
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{not-json`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Errorf("status: %d", resp.StatusCode)
	}
}
