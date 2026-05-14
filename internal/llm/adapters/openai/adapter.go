// Package openai implements the OpenAI Chat Completions adapter.
//
// Unlike Anthropic, OpenAI's streaming protocol has no explicit content
// block boundaries; the adapter synthesizes them so the IR event
// stream is always block-structured. Tool-call argument fragments are
// reassembled by tool_calls[i].index.
package openai

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/adapters"
)

const (
	defaultBaseURL = "https://api.openai.com"
	defaultTimeout = 5 * time.Minute
)

// Config holds adapter-level configuration.
type Config struct {
	APIKey       string
	BaseURL      string
	Organization string
	Project      string
	HTTPClient   *http.Client
	// ProviderName lets the Ollama adapter reuse this implementation
	// under a different name; defaults to "openai-direct".
	ProviderName string
	// ModelCaps overrides the built-in model→capability map for testing
	// and registry-driven configuration.
	ModelCaps map[string]ir.CapabilitySet
}

// Adapter is the OpenAI Provider implementation.
type Adapter struct {
	cfg    Config
	client *http.Client
}

var _ adapters.Provider = (*Adapter)(nil)

// New builds an Adapter.
func New(cfg Config) *Adapter {
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	if cfg.ProviderName == "" {
		cfg.ProviderName = "openai-direct"
	}
	cli := cfg.HTTPClient
	if cli == nil {
		cli = &http.Client{Timeout: defaultTimeout}
	}
	return &Adapter{cfg: cfg, client: cli}
}

func (a *Adapter) Name() string { return a.cfg.ProviderName }

func (a *Adapter) Capabilities(model string) ir.CapabilitySet {
	if a.cfg.ModelCaps != nil {
		if s, ok := a.cfg.ModelCaps[model]; ok {
			return s
		}
		return ir.CapabilitySet{}
	}
	return defaultModelCaps(model)
}

func (a *Adapter) Invoke(ctx context.Context, req *ir.Request) (*ir.Response, error) {
	body, err := renderRequest(req, false)
	if err != nil {
		return nil, err
	}
	httpReq, err := a.buildRequest(ctx, body, false)
	if err != nil {
		return nil, err
	}
	resp, err := a.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("openai: do request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, &APIError{StatusCode: resp.StatusCode, Body: string(errBody)}
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("openai: read response: %w", err)
	}
	return parseResponse(raw)
}

func (a *Adapter) Stream(ctx context.Context, req *ir.Request) (<-chan ir.Event, error) {
	body, err := renderRequest(req, true)
	if err != nil {
		return nil, err
	}
	httpReq, err := a.buildRequest(ctx, body, true)
	if err != nil {
		return nil, err
	}
	resp, err := a.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("openai: do stream request: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		return nil, &APIError{StatusCode: resp.StatusCode, Body: string(errBody)}
	}

	out := make(chan ir.Event, 16)
	go func() {
		defer close(out)
		defer resp.Body.Close()
		projectStream(ctx, resp.Body, out)
	}()
	return out, nil
}

func (a *Adapter) buildRequest(ctx context.Context, body []byte, stream bool) (*http.Request, error) {
	url := strings.TrimRight(a.cfg.BaseURL, "/") + "/v1/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("openai: new request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if a.cfg.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+a.cfg.APIKey)
	}
	if a.cfg.Organization != "" {
		httpReq.Header.Set("OpenAI-Organization", a.cfg.Organization)
	}
	if a.cfg.Project != "" {
		httpReq.Header.Set("OpenAI-Project", a.cfg.Project)
	}
	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	return httpReq, nil
}

// APIError is returned for non-2xx HTTP responses.
type APIError struct {
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("openai: api error %d: %s", e.StatusCode, e.Body)
}

func (e *APIError) HTTPStatus() int { return e.StatusCode }

// defaultModelCaps is the built-in capability matrix; superseded at
// runtime by the model registry.
func defaultModelCaps(model string) ir.CapabilitySet {
	caps := ir.NewCapabilitySet(ir.CapStreaming, ir.CapTools, ir.CapParallelTools, ir.CapStructuredOutput)
	switch {
	case strings.HasPrefix(model, "gpt-4o"),
		strings.HasPrefix(model, "gpt-4-turbo"),
		strings.HasPrefix(model, "gpt-4-vision"),
		strings.HasPrefix(model, "gpt-4.1"),
		strings.HasPrefix(model, "gpt-5"):
		caps.Add(ir.CapVision)
		caps.Add(ir.CapLogprobs)
	case strings.HasPrefix(model, "o1"),
		strings.HasPrefix(model, "o3"),
		strings.HasPrefix(model, "o4"):
		caps.Add(ir.CapThinking)
		// Reasoning models historically lacked function-calling on some
		// generations; treat conservatively unless registry overrides.
	}
	return caps
}
