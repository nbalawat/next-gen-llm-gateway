package batch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	llmbatch "github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/batch"
)

// programmedProvider is a real ProviderBatch that returns scripted
// values across Submit/Poll/Results calls.
type programmedProvider struct {
	mu       sync.Mutex
	submitID string
	pollSeq  []llmbatch.PollResult
	pollIdx  int
	results  []llmbatch.Result
	subErr   error
}

func (p *programmedProvider) Name() string { return "scripted" }
func (p *programmedProvider) Submit(_ context.Context, _ []llmbatch.Request) (string, error) {
	if p.subErr != nil {
		return "", p.subErr
	}
	return p.submitID, nil
}
func (p *programmedProvider) Poll(_ context.Context, _ string) (llmbatch.PollResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pollIdx >= len(p.pollSeq) {
		return p.pollSeq[len(p.pollSeq)-1], nil
	}
	pr := p.pollSeq[p.pollIdx]
	p.pollIdx++
	return pr, nil
}
func (p *programmedProvider) Results(_ context.Context, _ string) ([]llmbatch.Result, error) {
	return p.results, nil
}

func newTestService(t *testing.T, prov *programmedProvider) *llmbatch.Service {
	t.Helper()
	svc := llmbatch.NewService(llmbatch.NewMemoryStore(), prov)
	svc.PollInterval = 25 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	svc.Start(ctx)
	t.Cleanup(func() { cancel(); svc.Stop() })
	return svc
}

func mountServer(t *testing.T, svc *llmbatch.Service, defaultProvider string) *httptest.Server {
	t.Helper()
	h := NewHandler(svc, defaultProvider)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestIngress_CreateAndStatus(t *testing.T) {
	prov := &programmedProvider{
		submitID: "msgbatch_test1",
		pollSeq: []llmbatch.PollResult{
			{Status: llmbatch.JobInProgress, SucceededCount: 0},
		},
	}
	svc := newTestService(t, prov)
	srv := mountServer(t, svc, "scripted")

	body := `{
		"requests": [
			{"custom_id": "r1", "params": {
				"model": "claude-haiku-4-5",
				"max_tokens": 32,
				"messages": [{"role":"user","content":"hi"}]
			}}
		]
	}`
	resp, err := http.Post(srv.URL+"/v1/messages/batches", "application/json", strings.NewReader(body))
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
	if got["type"] != "message_batch" {
		t.Errorf("type: %v", got["type"])
	}
	if got["processing_status"] != "in_progress" {
		t.Errorf("status: %v", got["processing_status"])
	}
	id := got["id"].(string)
	if !strings.HasPrefix(id, "batch_") {
		t.Errorf("id prefix: %q", id)
	}

	// GET status.
	resp2, err := http.Get(srv.URL + "/v1/messages/batches/" + id)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Errorf("status get: %d", resp2.StatusCode)
	}
}

func TestIngress_RequiresCustomID(t *testing.T) {
	prov := &programmedProvider{submitID: "x"}
	svc := newTestService(t, prov)
	srv := mountServer(t, svc, "scripted")
	body := `{"requests":[{"params":{"model":"m","messages":[{"role":"user","content":"hi"}]}}]}`
	resp, err := http.Post(srv.URL+"/v1/messages/batches", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Errorf("expected 400, got %d", resp.StatusCode)
	}
}

func TestIngress_ResultsNotReadyWhileInProgress(t *testing.T) {
	prov := &programmedProvider{
		submitID: "x",
		pollSeq:  []llmbatch.PollResult{{Status: llmbatch.JobInProgress}},
	}
	svc := newTestService(t, prov)
	srv := mountServer(t, svc, "scripted")
	body := `{"requests":[{"custom_id":"r1","params":{"model":"m","messages":[{"role":"user","content":"hi"}]}}]}`
	resp, err := http.Post(srv.URL+"/v1/messages/batches", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	var got map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&got)
	id := got["id"].(string)
	_ = resp.Body.Close()

	r2, err := http.Get(srv.URL + "/v1/messages/batches/" + id + "/results")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer r2.Body.Close()
	if r2.StatusCode != http.StatusConflict {
		t.Errorf("expected 409 not_ready, got %d", r2.StatusCode)
	}
}

func TestIngress_ResultsAvailableAfterCompletion(t *testing.T) {
	prov := &programmedProvider{
		submitID: "x",
		pollSeq: []llmbatch.PollResult{
			{Status: llmbatch.JobInProgress},
			{Status: llmbatch.JobCompleted, SucceededCount: 1},
		},
		results: []llmbatch.Result{
			{CustomID: "r1", Response: &ir.Response{ID: "msg_1", Model: "m", Role: ir.RoleAssistant,
				Content: ir.Content{&ir.TextBlock{Text: "hello"}}, StopReason: "end_turn"}},
		},
	}
	svc := newTestService(t, prov)
	srv := mountServer(t, svc, "scripted")
	body := `{"requests":[{"custom_id":"r1","params":{"model":"m","messages":[{"role":"user","content":"hi"}]}}]}`
	resp, err := http.Post(srv.URL+"/v1/messages/batches", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	var got map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&got)
	id := got["id"].(string)
	_ = resp.Body.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r2, err := http.Get(srv.URL + "/v1/messages/batches/" + id + "/results")
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		body, _ := io.ReadAll(r2.Body)
		_ = r2.Body.Close()
		if r2.StatusCode == 200 {
			var first map[string]any
			_ = json.Unmarshal(stripFirstLine(body), &first)
			if first["custom_id"] != "r1" {
				t.Errorf("first line custom_id: %v", first["custom_id"])
			}
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatal("batch never became ready")
}

func TestIngress_NotFound(t *testing.T) {
	svc := newTestService(t, &programmedProvider{submitID: "x"})
	srv := mountServer(t, svc, "scripted")
	r, err := http.Get(srv.URL + "/v1/messages/batches/batch_zzz")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusNotFound {
		t.Errorf("status: %d", r.StatusCode)
	}
}

func TestIngress_SubmitProviderErrorPersistsPending(t *testing.T) {
	prov := &programmedProvider{
		subErr:  errors.New("temporarily unavailable"),
		pollSeq: []llmbatch.PollResult{{Status: llmbatch.JobInProgress}},
	}
	svc := newTestService(t, prov)
	srv := mountServer(t, svc, "scripted")
	body := `{"requests":[{"custom_id":"r1","params":{"model":"m","messages":[{"role":"user","content":"hi"}]}}]}`
	resp, err := http.Post(srv.URL+"/v1/messages/batches", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	// Submission accepts the job even though upstream is temporarily
	// failing; the poller will retry. Returned status is "in_progress".
	if resp.StatusCode != 200 {
		t.Errorf("status: %d", resp.StatusCode)
	}
	var got map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&got)
	if got["processing_status"] != "in_progress" {
		t.Errorf("status: %v", got["processing_status"])
	}
}

// stripFirstLine isolates the first NDJSON line for assertion.
func stripFirstLine(b []byte) []byte {
	for i, c := range b {
		if c == '\n' {
			return b[:i]
		}
	}
	return b
}
