package batch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// anthropicBatchStub is a real httptest.Server emulating the three
// Anthropic Message Batches endpoints. The adapter is exercised
// against real HTTP and real wire format.
type anthropicBatchStub struct {
	srv         *httptest.Server
	upstreamID  string
	pollStatus  string         // "in_progress" | "ended"
	resultsJSON string         // raw JSONL body
	lastSubmit  map[string]any // last submission body
}

func newAnthropicBatchStub(t *testing.T, upstreamID string) *anthropicBatchStub {
	t.Helper()
	stub := &anthropicBatchStub{upstreamID: upstreamID, pollStatus: "in_progress"}
	stub.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/messages/batches":
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &stub.lastSubmit)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   stub.upstreamID,
				"type": "message_batch",
				"processing_status": "in_progress",
				"request_counts":    map[string]int{"processing": 1},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/results"):
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = w.Write([]byte(stub.resultsJSON))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/messages/batches/"):
			counts := map[string]int{"processing": 0, "succeeded": 1, "errored": 0}
			if stub.pollStatus == "in_progress" {
				counts = map[string]int{"processing": 1, "succeeded": 0}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   stub.upstreamID,
				"type": "message_batch",
				"processing_status": stub.pollStatus,
				"request_counts":    counts,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(stub.srv.Close)
	return stub
}

func TestAnthropicBatch_SubmitPostsRealBody(t *testing.T) {
	stub := newAnthropicBatchStub(t, "msgbatch_T1")
	ab := &AnthropicBatch{
		APIKey:     "test",
		BaseURL:    stub.srv.URL,
		APIVersion: "2023-06-01",
		HTTPClient: stub.srv.Client(),
	}
	upstreamID, err := ab.Submit(context.Background(), []Request{
		{CustomID: "r1", Params: &ir.Request{
			Model:    "claude-haiku-4-5",
			Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
		}},
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if upstreamID != "msgbatch_T1" {
		t.Errorf("upstream id: %q", upstreamID)
	}
	requests := stub.lastSubmit["requests"].([]any)
	if len(requests) != 1 {
		t.Fatalf("requests: %v", requests)
	}
	first := requests[0].(map[string]any)
	if first["custom_id"] != "r1" {
		t.Errorf("custom_id: %v", first["custom_id"])
	}
	params := first["params"].(map[string]any)
	if params["model"] != "claude-haiku-4-5" {
		t.Errorf("params.model: %v", params["model"])
	}
}

func TestAnthropicBatch_PollAndResults(t *testing.T) {
	stub := newAnthropicBatchStub(t, "msgbatch_T2")
	ab := &AnthropicBatch{BaseURL: stub.srv.URL, HTTPClient: stub.srv.Client()}

	pr, err := ab.Poll(context.Background(), "msgbatch_T2")
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if pr.Status != JobInProgress {
		t.Errorf("initial status: %q", pr.Status)
	}

	stub.pollStatus = "ended"
	stub.resultsJSON = `{"custom_id":"r1","result":{"type":"succeeded","message":{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}}}` + "\n" +
		`{"custom_id":"r2","result":{"type":"errored","error":{"type":"overloaded_error","message":"slow"}}}` + "\n"

	pr2, _ := ab.Poll(context.Background(), "msgbatch_T2")
	if pr2.Status != JobCompleted {
		t.Errorf("final status: %q", pr2.Status)
	}
	if pr2.SucceededCount != 1 {
		t.Errorf("succeeded count: %d", pr2.SucceededCount)
	}

	results, err := ab.Results(context.Background(), "msgbatch_T2")
	if err != nil {
		t.Fatalf("results: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("results count: %d", len(results))
	}
	if results[0].CustomID != "r1" || results[0].Response == nil {
		t.Errorf("r1: %+v", results[0])
	}
	if tb := results[0].Response.Content[0].(*ir.TextBlock); tb.Text != "hi" {
		t.Errorf("r1 content: %#v", results[0].Response.Content[0])
	}
	if results[1].Error == nil || results[1].Error.Type != "overloaded_error" {
		t.Errorf("r2 error: %+v", results[1].Error)
	}
}
