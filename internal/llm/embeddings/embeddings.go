// Package embeddings defines the embedding-provider interface and a
// real OpenAI-compatible implementation that works against OpenAI's
// /v1/embeddings endpoint and Ollama's OpenAI-compat surface.
package embeddings

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Request is the normalized embedding request shape used inside the gateway.
type Request struct {
	Model string
	Input []string
	// EncodingFormat is optional; OpenAI accepts "float" (default) or "base64".
	EncodingFormat string
	// Dimensions optionally requests a truncated vector (where supported).
	Dimensions int
	// User is an opaque caller fingerprint forwarded to upstream for abuse rate-limiting.
	User string
}

// Response is the normalized embedding response.
type Response struct {
	Model      string
	Embeddings [][]float64
	Usage      Usage
}

// Usage is the token-accounting summary.
type Usage struct {
	InputTokens int
	TotalTokens int
}

// Embedder is implemented by any provider that produces vectors.
type Embedder interface {
	Name() string
	Embed(ctx context.Context, req *Request) (*Response, error)
}

// OpenAICompatConfig configures an OpenAI-shape embeddings adapter.
type OpenAICompatConfig struct {
	APIKey       string
	BaseURL      string // "https://api.openai.com" or e.g. "http://localhost:11434"
	HTTPClient   *http.Client
	ProviderName string // override for Ollama; default "openai-embeddings"
}

// OpenAICompatEmbedder talks OpenAI's /v1/embeddings wire format.
type OpenAICompatEmbedder struct {
	cfg    OpenAICompatConfig
	client *http.Client
}

// NewOpenAICompat constructs the adapter.
func NewOpenAICompat(cfg OpenAICompatConfig) *OpenAICompatEmbedder {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.openai.com"
	}
	if cfg.ProviderName == "" {
		cfg.ProviderName = "openai-embeddings"
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 60 * time.Second}
	}
	return &OpenAICompatEmbedder{cfg: cfg, client: cfg.HTTPClient}
}

func (e *OpenAICompatEmbedder) Name() string { return e.cfg.ProviderName }

// wireRequest matches OpenAI's request shape.
type wireRequest struct {
	Model          string `json:"model"`
	Input          any    `json:"input"`
	EncodingFormat string `json:"encoding_format,omitempty"`
	Dimensions     int    `json:"dimensions,omitempty"`
	User           string `json:"user,omitempty"`
}

type wireResponse struct {
	Object string         `json:"object"`
	Model  string         `json:"model"`
	Data   []wireDatum    `json:"data"`
	Usage  wireUsage      `json:"usage"`
}

type wireDatum struct {
	Object    string    `json:"object"`
	Index     int       `json:"index"`
	Embedding []float64 `json:"embedding"`
}

type wireUsage struct {
	PromptTokens int `json:"prompt_tokens"`
	TotalTokens  int `json:"total_tokens"`
}

func (e *OpenAICompatEmbedder) Embed(ctx context.Context, r *Request) (*Response, error) {
	if r.Model == "" {
		return nil, fmt.Errorf("embeddings: model required")
	}
	if len(r.Input) == 0 {
		return nil, fmt.Errorf("embeddings: input must be non-empty")
	}

	var input any
	if len(r.Input) == 1 {
		input = r.Input[0]
	} else {
		input = r.Input
	}
	body, err := json.Marshal(wireRequest{
		Model:          r.Model,
		Input:          input,
		EncodingFormat: r.EncodingFormat,
		Dimensions:     r.Dimensions,
		User:           r.User,
	})
	if err != nil {
		return nil, err
	}

	url := strings.TrimRight(e.cfg.BaseURL, "/") + "/v1/embeddings"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.cfg.APIKey)
	}

	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embeddings: do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, &APIError{StatusCode: resp.StatusCode, Body: string(errBody)}
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("embeddings: read: %w", err)
	}
	var w wireResponse
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, fmt.Errorf("embeddings: parse: %w", err)
	}
	out := &Response{
		Model: w.Model,
		Usage: Usage{InputTokens: w.Usage.PromptTokens, TotalTokens: w.Usage.TotalTokens},
	}
	// Sort by index to be deterministic.
	out.Embeddings = make([][]float64, len(w.Data))
	for _, d := range w.Data {
		if d.Index < 0 || d.Index >= len(w.Data) {
			return nil, fmt.Errorf("embeddings: out-of-range index %d", d.Index)
		}
		out.Embeddings[d.Index] = d.Embedding
	}
	return out, nil
}

// APIError mirrors the chat-adapter error type.
type APIError struct {
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("embeddings: api error %d: %s", e.StatusCode, e.Body)
}

func (e *APIError) HTTPStatus() int { return e.StatusCode }
