package embeddings

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	llmembed "github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/embeddings"
)

// newEmbeddingsUpstream spins up an httptest.Server that speaks the
// real OpenAI /v1/embeddings wire format. The ingress handler tests
// dispatch through a real OpenAICompatEmbedder pointed at this server,
// so the entire request lifecycle goes through real adapter and real
// protocol bytes.
func newEmbeddingsUpstream(t *testing.T) (string, *int64) {
	t.Helper()
	var requestCount int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		body, _ := io.ReadAll(r.Body)
		var in struct {
			Model string `json:"model"`
			Input any    `json:"input"`
		}
		_ = json.Unmarshal(body, &in)
		var n int
		switch v := in.Input.(type) {
		case string:
			n = 1
		case []any:
			n = len(v)
		}
		data := make([]map[string]any, n)
		for i := 0; i < n; i++ {
			data[i] = map[string]any{
				"object":    "embedding",
				"index":     i,
				"embedding": []float64{float64(i) * 0.1, 0.5},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"model":  in.Model,
			"data":   data,
			"usage":  map[string]int{"prompt_tokens": n, "total_tokens": n},
		})
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &requestCount
}

func newRealEmbedder(t *testing.T, name string) (llmembed.Embedder, *int64) {
	t.Helper()
	url, count := newEmbeddingsUpstream(t)
	return llmembed.NewOpenAICompat(llmembed.OpenAICompatConfig{
		BaseURL:      url,
		ProviderName: name,
	}), count
}

func TestHandler_StringInput(t *testing.T) {
	e, _ := newRealEmbedder(t, "real")
	srv := httptest.NewServer(NewHandler(&FixedResolver{E: e}))
	t.Cleanup(srv.Close)
	resp, err := http.Post(srv.URL+"/v1/embeddings", "application/json",
		strings.NewReader(`{"model":"m","input":"hello"}`))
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
	if got["model"] != "m" {
		t.Errorf("model: %v", got["model"])
	}
	data := got["data"].([]any)
	if len(data) != 1 {
		t.Fatalf("data: %v", data)
	}
}

func TestHandler_BatchInput(t *testing.T) {
	e, _ := newRealEmbedder(t, "real")
	srv := httptest.NewServer(NewHandler(&FixedResolver{E: e}))
	t.Cleanup(srv.Close)
	resp, err := http.Post(srv.URL+"/v1/embeddings", "application/json",
		strings.NewReader(`{"model":"m","input":["a","bbb","cc"]}`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	var got map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&got)
	if data := got["data"].([]any); len(data) != 3 {
		t.Errorf("expected 3 items: %v", data)
	}
}

func TestHandler_RejectsMissingFields(t *testing.T) {
	e, _ := newRealEmbedder(t, "real")
	srv := httptest.NewServer(NewHandler(&FixedResolver{E: e}))
	t.Cleanup(srv.Close)
	bad := []string{
		`{"input":"x"}`,
		`{"model":"m"}`,
		`{"model":"m","input":1}`,
	}
	for _, b := range bad {
		resp, err := http.Post(srv.URL+"/v1/embeddings", "application/json", strings.NewReader(b))
		if err != nil {
			t.Fatalf("POST: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Errorf("body %q: status %d", b, resp.StatusCode)
		}
	}
}

func TestModelMappedResolver(t *testing.T) {
	e1, _ := newRealEmbedder(t, "real-1")
	e2, _ := newRealEmbedder(t, "real-2")
	r := NewModelMappedResolver(map[string]llmembed.Embedder{
		"text-embedding-3-small": e1,
	}, e2)
	got1, _ := r.Embedder("text-embedding-3-small")
	if got1 != e1 {
		t.Error("specific model didn't match")
	}
	got2, _ := r.Embedder("unknown")
	if got2 != e2 {
		t.Error("fallback not used")
	}
}
