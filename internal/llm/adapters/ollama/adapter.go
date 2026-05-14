// Package ollama implements the Ollama adapter.
//
// Ollama exposes an OpenAI-compatible /v1/chat/completions endpoint
// (and a native /api/chat). We use the compatibility surface so this
// adapter is a thin wrapper around the OpenAI adapter with:
//   - a different default BaseURL (http://localhost:11434)
//   - a different ProviderName ("ollama")
//   - a conservative capability matrix (no thinking; vision only for
//     known multimodal models)
//
// The "no fakes" rule is respected: this adapter calls real Ollama.
// Live tests are gated on OLLAMA_HOST being set so CI does not require
// a running Ollama instance.
package ollama

import (
	"context"
	"net/http"
	"strings"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/adapters"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/adapters/openai"
)

const defaultBaseURL = "http://localhost:11434"

// Config holds Ollama-specific overrides.
type Config struct {
	BaseURL    string
	HTTPClient *http.Client
	// ModelCaps lets the registry override the default capability map.
	ModelCaps map[string]ir.CapabilitySet
}

// Adapter wraps the OpenAI adapter with Ollama-specific defaults.
type Adapter struct {
	inner *openai.Adapter
}

var _ adapters.Provider = (*Adapter)(nil)

func New(cfg Config) *Adapter {
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	caps := cfg.ModelCaps
	if caps == nil {
		caps = make(map[string]ir.CapabilitySet)
	}
	inner := openai.New(openai.Config{
		BaseURL:      cfg.BaseURL,
		HTTPClient:   cfg.HTTPClient,
		ProviderName: "ollama",
		ModelCaps:    caps,
	})
	return &Adapter{inner: inner}
}

func (a *Adapter) Name() string { return a.inner.Name() }

// Capabilities first consults the overridden map (registry-driven), then
// falls back to a built-in heuristic by model name prefix.
func (a *Adapter) Capabilities(model string) ir.CapabilitySet {
	if got := a.inner.Capabilities(model); len(got) > 0 {
		return got
	}
	return defaultCaps(model)
}

func (a *Adapter) Invoke(ctx context.Context, req *ir.Request) (*ir.Response, error) {
	return a.inner.Invoke(ctx, req)
}

func (a *Adapter) Stream(ctx context.Context, req *ir.Request) (<-chan ir.Event, error) {
	return a.inner.Stream(ctx, req)
}

// defaultCaps returns a conservative capability set for unknown
// Ollama models: streaming + tools only. Multimodal models that are
// known to support vision are upgraded.
func defaultCaps(model string) ir.CapabilitySet {
	caps := ir.NewCapabilitySet(ir.CapStreaming, ir.CapTools)
	lower := strings.ToLower(model)
	switch {
	case strings.HasPrefix(lower, "llava"),
		strings.HasPrefix(lower, "bakllava"),
		strings.HasPrefix(lower, "moondream"),
		strings.Contains(lower, "vision"):
		caps.Add(ir.CapVision)
	}
	return caps
}
