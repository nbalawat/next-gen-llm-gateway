package anthropic

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	adapter "github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/adapters/anthropic"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/middleware/capability"
)

// newAnthropicUpstreamServer is a real httptest.Server that speaks
// Anthropic Messages wire format. The ingress handler tests dispatch
// through a real anthropic.Adapter pointed at this server, so the
// entire request lifecycle (ingress parse → IR → adapter → real wire
// → SSE/JSON → IR → ingress render) is exercised end-to-end.
func newAnthropicUpstreamServer(t *testing.T, replyText string) *httptest.Server {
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
			emit("message_start", `{"type":"message_start","message":{"id":"msg_test","model":"claude-opus-4-7","role":"assistant","content":[],"usage":{"input_tokens":2,"output_tokens":0}}}`)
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
			emit("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`)
			emit("message_stop", `{"type":"message_stop"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		body2, _ := json.Marshal(map[string]any{
			"id":      "msg_test",
			"type":    "message",
			"role":    "assistant",
			"model":   "claude-opus-4-7",
			"content": []map[string]any{{"type": "text", "text": replyText}},
			"stop_reason": "end_turn",
			"usage":   map[string]int{"input_tokens": 2, "output_tokens": 2},
		})
		_, _ = w.Write(body2)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newRealAdapter returns a real anthropic.Adapter wired to a real
// httptest server, with the given declared capabilities (used by the
// capability-mismatch tests to constrain what the adapter advertises).
func newRealAdapter(t *testing.T, replyText string, caps ir.CapabilitySet) *adapter.Adapter {
	t.Helper()
	srv := newAnthropicUpstreamServer(t, replyText)
	cfg := adapter.Config{
		APIKey:  "test",
		BaseURL: srv.URL,
	}
	if caps != nil {
		cfg.DefaultCaps = caps
	}
	return adapter.New(cfg)
}

func mustNewIngressServer(t *testing.T, replyText string, caps ir.CapabilitySet) *httptest.Server {
	t.Helper()
	a := newRealAdapter(t, replyText, caps)
	h := NewHandler(NewSoleProviderDispatcher(a))
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func TestHandler_NonStreamingRoundTrip(t *testing.T) {
	srv := mustNewIngressServer(t, "pong", nil)

	body := `{
		"model":"claude-opus-4-7",
		"messages":[{"role":"user","content":"ping"}],
		"max_tokens":64
	}`
	resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	var got map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got["type"] != "message" {
		t.Errorf("type: %v", got["type"])
	}
	if got["role"] != "assistant" {
		t.Errorf("role: %v", got["role"])
	}
	if got["model"] != "claude-opus-4-7" {
		t.Errorf("model: %v", got["model"])
	}
	content := got["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content: %v", content)
	}
	cb := content[0].(map[string]any)
	if cb["type"] != "text" || cb["text"] != "pong" {
		t.Errorf("content[0]: %#v", cb)
	}
}

func TestHandler_StreamingSSE(t *testing.T) {
	srv := mustNewIngressServer(t, "Hi", nil)

	body := `{
		"model":"claude-opus-4-7",
		"messages":[{"role":"user","content":"stream"}],
		"max_tokens":64,
		"stream":true
	}`
	resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Errorf("content-type: %q", ct)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	var events []string
	var text bytes.Buffer
	var dataBuf strings.Builder
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			data := strings.TrimSpace(dataBuf.String())
			dataBuf.Reset()
			if data == "" {
				continue
			}
			var probe struct {
				Type  string `json:"type"`
				Delta struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"delta"`
			}
			_ = json.Unmarshal([]byte(data), &probe)
			events = append(events, probe.Type)
			if probe.Delta.Type == "text_delta" {
				text.WriteString(probe.Delta.Text)
			}
		}
		if strings.HasPrefix(line, "data:") {
			dataBuf.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	want := []string{
		"message_start",
		"content_block_start",
		"content_block_delta",
		"content_block_delta",
		"content_block_stop",
		"message_delta",
		"message_stop",
	}
	if len(events) != len(want) {
		t.Fatalf("events: got %v, want %v", events, want)
	}
	for i, e := range events {
		if e != want[i] {
			t.Errorf("event %d: got %q, want %q", i, e, want[i])
		}
	}
	if text.String() != "Hi" {
		t.Errorf("text: %q", text.String())
	}
}

func TestHandler_RejectsBadJSON(t *testing.T) {
	srv := mustNewIngressServer(t, "x", nil)
	resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(`{"model":}`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Errorf("status: %d", resp.StatusCode)
	}
}

func TestHandler_RejectsWrongMethod(t *testing.T) {
	srv := mustNewIngressServer(t, "x", nil)
	resp, err := http.Get(srv.URL + "/v1/messages")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("status: %d", resp.StatusCode)
	}
}

func TestHandler_CapabilityRefusal(t *testing.T) {
	// Adapter declares streaming-only via DefaultCaps; the request
	// requires vision (inferred from the image content block), so the
	// capability middleware returns 422 before dispatching.
	srv := mustNewIngressServer(t, "n/a", ir.NewCapabilitySet(ir.CapStreaming))

	body := `{
		"model":"vision-only",
		"messages":[{
			"role":"user",
			"content":[
				{"type":"text","text":"What's this?"},
				{"type":"image","source":{"type":"url","url":"https://x/y.png"}}
			]
		}]
	}`
	resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 422 capability mismatch, got %d: %s", resp.StatusCode, b)
	}
	var got map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&got)
	errObj := got["error"].(map[string]any)
	if errObj["type"] != "capability_mismatch" {
		t.Errorf("error type: %v", errObj["type"])
	}
	if errObj["degrade_header"] != capability.DegradeHeader {
		t.Errorf("degrade_header: %v", errObj["degrade_header"])
	}
}

func TestHandler_CapabilityDegradeOptIn(t *testing.T) {
	srv := mustNewIngressServer(t, "degraded", ir.NewCapabilitySet(ir.CapStreaming))

	body := `{
		"model":"vision-only",
		"messages":[{
			"role":"user",
			"content":[
				{"type":"text","text":"What's this?"},
				{"type":"image","source":{"type":"url","url":"https://x/y.png"}}
			]
		}]
	}`
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(capability.DegradeHeader, capability.DegradeAllow)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200 with degrade, got %d: %s", resp.StatusCode, b)
	}
}
