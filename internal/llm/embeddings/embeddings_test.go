package embeddings

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestEmbed_StringInputSerializesAsScalar(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var got struct {
			Input any `json:"input"`
		}
		_ = json.Unmarshal(body, &got)
		s, ok := got.Input.(string)
		if !ok || s != "hello" {
			t.Errorf("expected string input, got %T %v", got.Input, got.Input)
		}
		_, _ = w.Write([]byte(`{"object":"list","model":"m","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"usage":{"prompt_tokens":1,"total_tokens":1}}`))
	}))
	t.Cleanup(srv.Close)

	e := NewOpenAICompat(OpenAICompatConfig{APIKey: "k", BaseURL: srv.URL})
	resp, err := e.Embed(context.Background(), &Request{Model: "m", Input: []string{"hello"}})
	if err != nil {
		t.Fatalf("embed: %v", err)
	}
	if len(resp.Embeddings) != 1 || len(resp.Embeddings[0]) != 2 {
		t.Errorf("vector shape: %v", resp.Embeddings)
	}
}

func TestEmbed_BatchInputSerializesAsArray(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var got struct {
			Input any `json:"input"`
		}
		_ = json.Unmarshal(body, &got)
		arr, ok := got.Input.([]any)
		if !ok || len(arr) != 3 {
			t.Errorf("expected array input of len 3, got %T %v", got.Input, got.Input)
		}
		_, _ = w.Write([]byte(`{"object":"list","model":"m","data":[
			{"object":"embedding","index":0,"embedding":[0.1]},
			{"object":"embedding","index":1,"embedding":[0.2]},
			{"object":"embedding","index":2,"embedding":[0.3]}
		],"usage":{"prompt_tokens":3,"total_tokens":3}}`))
	}))
	t.Cleanup(srv.Close)

	e := NewOpenAICompat(OpenAICompatConfig{APIKey: "k", BaseURL: srv.URL})
	resp, err := e.Embed(context.Background(), &Request{Model: "m", Input: []string{"a", "b", "c"}})
	if err != nil {
		t.Fatalf("embed: %v", err)
	}
	if len(resp.Embeddings) != 3 {
		t.Fatalf("count: %d", len(resp.Embeddings))
	}
	if resp.Embeddings[0][0] != 0.1 || resp.Embeddings[1][0] != 0.2 || resp.Embeddings[2][0] != 0.3 {
		t.Errorf("vectors out of order: %v", resp.Embeddings)
	}
}

func TestEmbed_ReordersByIndex(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","model":"m","data":[
			{"object":"embedding","index":2,"embedding":[0.3]},
			{"object":"embedding","index":0,"embedding":[0.1]},
			{"object":"embedding","index":1,"embedding":[0.2]}
		],"usage":{"prompt_tokens":3,"total_tokens":3}}`))
	}))
	t.Cleanup(srv.Close)

	e := NewOpenAICompat(OpenAICompatConfig{BaseURL: srv.URL})
	resp, _ := e.Embed(context.Background(), &Request{Model: "m", Input: []string{"a", "b", "c"}})
	if resp.Embeddings[0][0] != 0.1 || resp.Embeddings[1][0] != 0.2 || resp.Embeddings[2][0] != 0.3 {
		t.Errorf("not reordered: %v", resp.Embeddings)
	}
}

func TestEmbed_RejectsEmpty(t *testing.T) {
	e := NewOpenAICompat(OpenAICompatConfig{})
	if _, err := e.Embed(context.Background(), &Request{Model: "m"}); err == nil {
		t.Error("expected error on empty input")
	}
	if _, err := e.Embed(context.Background(), &Request{Input: []string{"x"}}); err == nil {
		t.Error("expected error on missing model")
	}
}

func TestEmbed_PropagatesHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
	}))
	t.Cleanup(srv.Close)
	e := NewOpenAICompat(OpenAICompatConfig{BaseURL: srv.URL})
	_, err := e.Embed(context.Background(), &Request{Model: "m", Input: []string{"x"}})
	if err == nil {
		t.Fatal("expected error")
	}
	apiErr, ok := err.(*APIError)
	if !ok || apiErr.StatusCode != 429 {
		t.Errorf("expected APIError 429, got %T: %v", err, err)
	}
}
