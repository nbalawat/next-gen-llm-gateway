// Package gemini implements the Google Gemini (AI Studio) adapter.
//
// Gemini's wire format is the most architecturally different of the
// four v1 families:
//   - contents/parts instead of messages/content.
//   - role "model" for assistant; separate top-level systemInstruction.
//   - SSE streaming requires ?alt=sse.
//   - Function calls are streamed atomically (full args in one frame).
//   - Prompt caching is a pre-created resource referenced by name.
package gemini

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
	defaultBaseURL = "https://generativelanguage.googleapis.com/v1beta"
	defaultTimeout = 5 * time.Minute
)

// Config holds Gemini-specific adapter configuration.
type Config struct {
	APIKey     string
	BaseURL    string
	HTTPClient *http.Client
	// ModelCaps overrides the default capability matrix.
	ModelCaps map[string]ir.CapabilitySet
}

// Adapter is the Gemini Provider implementation.
type Adapter struct {
	cfg    Config
	client *http.Client
}

var _ adapters.Provider = (*Adapter)(nil)

func New(cfg Config) *Adapter {
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	cli := cfg.HTTPClient
	if cli == nil {
		cli = &http.Client{Timeout: defaultTimeout}
	}
	return &Adapter{cfg: cfg, client: cli}
}

func (a *Adapter) Name() string { return "gemini-aistudio" }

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
	body, err := renderRequest(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := a.buildRequest(ctx, req.Model, "generateContent", body)
	if err != nil {
		return nil, err
	}
	resp, err := a.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gemini: do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, &APIError{StatusCode: resp.StatusCode, Body: string(errBody)}
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("gemini: read: %w", err)
	}
	out, err := parseResponse(raw)
	if err != nil {
		return nil, err
	}
	if out.Model == "" {
		out.Model = req.Model
	}
	return out, nil
}

func (a *Adapter) Stream(ctx context.Context, req *ir.Request) (<-chan ir.Event, error) {
	body, err := renderRequest(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := a.buildRequest(ctx, req.Model, "streamGenerateContent?alt=sse", body)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Accept", "text/event-stream")
	resp, err := a.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gemini: do stream: %w", err)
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

func (a *Adapter) buildRequest(ctx context.Context, model, op string, body []byte) (*http.Request, error) {
	url := fmt.Sprintf("%s/models/%s:%s",
		strings.TrimRight(a.cfg.BaseURL, "/"), model, op)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("gemini: new request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if a.cfg.APIKey != "" {
		httpReq.Header.Set("x-goog-api-key", a.cfg.APIKey)
	}
	return httpReq, nil
}

type APIError struct {
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("gemini: api error %d: %s", e.StatusCode, e.Body)
}

func (e *APIError) HTTPStatus() int { return e.StatusCode }

// defaultModelCaps gives a coarse capability matrix for Gemini models.
// The registry overrides this in production.
func defaultModelCaps(model string) ir.CapabilitySet {
	caps := ir.NewCapabilitySet(ir.CapStreaming, ir.CapTools, ir.CapParallelTools, ir.CapStructuredOutput, ir.CapVision)
	lower := strings.ToLower(model)
	if strings.Contains(lower, "gemini-2") || strings.Contains(lower, "gemini-1.5-pro") || strings.Contains(lower, "gemini-2.5") {
		caps.Add(ir.CapAudio)
		caps.Add(ir.CapVideo)
		caps.Add(ir.CapDocuments)
	}
	if strings.Contains(lower, "thinking") || strings.Contains(lower, "gemini-2.5-pro") {
		caps.Add(ir.CapThinking)
	}
	return caps
}
