// Package embeddings is the gateway's /v1/embeddings ingress handler.
// It speaks OpenAI's embeddings wire format on ingress and routes to a
// registered Embedder by model name.
package embeddings

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/embeddings"
)

// MaxRequestBytes caps inbound size.
const MaxRequestBytes = 8 << 20

// Resolver picks an Embedder for a model name.
type Resolver interface {
	Embedder(model string) (embeddings.Embedder, error)
}

// Handler serves POST /v1/embeddings.
type Handler struct {
	Resolver Resolver
}

// NewHandler builds the handler.
func NewHandler(r Resolver) *Handler { return &Handler{Resolver: r} }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST only")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxRequestBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read_error", err.Error())
		return
	}
	req, err := parseRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	embedder, err := h.Resolver.Embedder(req.Model)
	if err != nil {
		writeError(w, http.StatusNotFound, "model_not_found", err.Error())
		return
	}
	resp, err := embedder.Embed(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(renderResponse(resp))
}

// wireIn is the OpenAI /v1/embeddings request shape.
type wireIn struct {
	Model          string          `json:"model"`
	Input          json.RawMessage `json:"input"`
	EncodingFormat string          `json:"encoding_format,omitempty"`
	Dimensions     int             `json:"dimensions,omitempty"`
	User           string          `json:"user,omitempty"`
}

func parseRequest(body []byte) (*embeddings.Request, error) {
	var w wireIn
	if err := json.Unmarshal(body, &w); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	if w.Model == "" {
		return nil, fmt.Errorf("model is required")
	}
	if len(w.Input) == 0 {
		return nil, fmt.Errorf("input is required")
	}
	// input can be string OR array of strings OR array of token-arrays
	// (we accept the first two forms in v1).
	var single string
	if err := json.Unmarshal(w.Input, &single); err == nil {
		return &embeddings.Request{
			Model:          w.Model,
			Input:          []string{single},
			EncodingFormat: w.EncodingFormat,
			Dimensions:     w.Dimensions,
			User:           w.User,
		}, nil
	}
	var arr []string
	if err := json.Unmarshal(w.Input, &arr); err == nil {
		return &embeddings.Request{
			Model:          w.Model,
			Input:          arr,
			EncodingFormat: w.EncodingFormat,
			Dimensions:     w.Dimensions,
			User:           w.User,
		}, nil
	}
	return nil, fmt.Errorf("input must be a string or array of strings")
}

func renderResponse(r *embeddings.Response) map[string]any {
	data := make([]map[string]any, len(r.Embeddings))
	for i, vec := range r.Embeddings {
		data[i] = map[string]any{
			"object":    "embedding",
			"index":     i,
			"embedding": vec,
		}
	}
	return map[string]any{
		"object": "list",
		"model":  r.Model,
		"data":   data,
		"usage": map[string]any{
			"prompt_tokens": r.Usage.InputTokens,
			"total_tokens":  r.Usage.TotalTokens,
		},
	}
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"type": code, "message": message},
	})
}

// FixedResolver returns a single embedder for any model. Convenience
// for tests and single-provider deployments.
type FixedResolver struct {
	E embeddings.Embedder
}

func (f *FixedResolver) Embedder(_ string) (embeddings.Embedder, error) {
	if f.E == nil {
		return nil, fmt.Errorf("no embedder configured")
	}
	return f.E, nil
}

// modelMappedResolver is a small router by model→embedder mapping. Used
// when multiple embedding providers are wired (e.g. OpenAI + Ollama).
type modelMappedResolver struct {
	byModel  map[string]embeddings.Embedder
	fallback embeddings.Embedder
}

// NewModelMappedResolver builds a Resolver with per-model overrides and
// an optional fallback.
func NewModelMappedResolver(byModel map[string]embeddings.Embedder, fallback embeddings.Embedder) Resolver {
	return &modelMappedResolver{byModel: byModel, fallback: fallback}
}

func (r *modelMappedResolver) Embedder(model string) (embeddings.Embedder, error) {
	if e, ok := r.byModel[model]; ok {
		return e, nil
	}
	if r.fallback != nil {
		return r.fallback, nil
	}
	return nil, fmt.Errorf("no embedder for model %q", model)
}

// Compile-time interface assertions.
var _ Resolver = (*FixedResolver)(nil)
var _ http.Handler = (*Handler)(nil)

// _ ctxRef keeps the context import used.
var _ = context.Background
