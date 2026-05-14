// Package anthropic implements the Anthropic Messages adapter.
//
// The IR is shaped after Anthropic's content-block model, so this is
// the canonical "lossless" adapter. Provider-specific fields are
// honored via ir.ProviderExtensions.Anthropic; nothing is silently
// downgraded.
package anthropic

import (
	"bufio"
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
	defaultBaseURL    = "https://api.anthropic.com"
	defaultAPIVersion = "2023-06-01"
	defaultTimeout    = 5 * time.Minute
)

// Config holds adapter-level configuration.
type Config struct {
	APIKey     string
	BaseURL    string // default https://api.anthropic.com
	APIVersion string // default 2023-06-01
	HTTPClient *http.Client
	// ModelCaps overrides the built-in model→capability map for testing.
	ModelCaps map[string]ir.CapabilitySet
	// DefaultCaps is returned when ModelCaps is set but the requested
	// model is not in the map. Useful for tests that drive multiple
	// concrete models with a uniform capability declaration.
	DefaultCaps ir.CapabilitySet
	// ProviderName overrides the default "anthropic-direct" name. Used
	// when multiple Anthropic-compatible upstreams (e.g. Bedrock, Vertex,
	// or test servers) need to register under distinct provider names.
	ProviderName string
}

// Adapter is the Anthropic Provider implementation.
type Adapter struct {
	cfg    Config
	client *http.Client
}

var _ adapters.Provider = (*Adapter)(nil)

// New builds an Adapter. APIKey may be empty if the caller is exclusively
// pointing at a test server that does not check it.
func New(cfg Config) *Adapter {
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	if cfg.APIVersion == "" {
		cfg.APIVersion = defaultAPIVersion
	}
	cli := cfg.HTTPClient
	if cli == nil {
		cli = &http.Client{Timeout: defaultTimeout}
	}
	return &Adapter{cfg: cfg, client: cli}
}

func (a *Adapter) Name() string {
	if a.cfg.ProviderName != "" {
		return a.cfg.ProviderName
	}
	return "anthropic-direct"
}

// Capabilities returns the capability set declared for a model.
// Unknown models receive an empty set, which causes the capability
// middleware to refuse any non-trivial request.
func (a *Adapter) Capabilities(model string) ir.CapabilitySet {
	// 1. Per-model override wins.
	if s, ok := a.cfg.ModelCaps[model]; ok {
		return s
	}
	// 2. Default override applies if set.
	if len(a.cfg.DefaultCaps) > 0 {
		return a.cfg.DefaultCaps
	}
	// 3. When ModelCaps is non-nil but empty for this model, surface
	// no declared caps — the registry has been intentionally locked.
	if a.cfg.ModelCaps != nil {
		return ir.CapabilitySet{}
	}
	// 4. Built-in heuristics.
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
		return nil, fmt.Errorf("anthropic: do request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, &APIError{
			StatusCode: resp.StatusCode,
			Body:       string(errBody),
		}
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("anthropic: read response: %w", err)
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
		return nil, fmt.Errorf("anthropic: do stream request: %w", err)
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
		parseSSE(ctx, resp.Body, out)
	}()
	return out, nil
}

func (a *Adapter) buildRequest(ctx context.Context, body []byte, stream bool) (*http.Request, error) {
	url := strings.TrimRight(a.cfg.BaseURL, "/") + "/v1/messages"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("anthropic: new request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("anthropic-version", a.cfg.APIVersion)
	if a.cfg.APIKey != "" {
		httpReq.Header.Set("x-api-key", a.cfg.APIKey)
	}
	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	return httpReq, nil
}

// parseSSE consumes Anthropic's text/event-stream output and pushes
// translated IR events onto out. It returns when the body is exhausted
// or the context is cancelled.
func parseSSE(ctx context.Context, body io.Reader, out chan<- ir.Event) {
	scanner := bufio.NewScanner(body)
	// SSE frames may exceed the default 64KB; bump the buffer.
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var dataLines []string
	flush := func() {
		if len(dataLines) == 0 {
			return
		}
		joined := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		ev, err := parseStreamEvent([]byte(joined))
		if err != nil {
			select {
			case <-ctx.Done():
			case out <- &ir.ErrorEvt{Code: "parse_error", Message: err.Error()}:
			}
			return
		}
		select {
		case <-ctx.Done():
		case out <- ev:
		}
	}

	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, ":"):
			// SSE comment / keep-alive
			continue
		case strings.HasPrefix(line, "data:"):
			dataLines = append(dataLines, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		case strings.HasPrefix(line, "event:"):
			// Anthropic emits both "event:" header and "type" field in the
			// payload. We rely on the JSON "type" so this is informational.
			continue
		}
	}
	flush()
	if err := scanner.Err(); err != nil {
		select {
		case <-ctx.Done():
		case out <- &ir.ErrorEvt{Code: "read_error", Message: err.Error()}:
		}
	}
}

// APIError is returned for non-2xx HTTP responses from Anthropic.
type APIError struct {
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("anthropic: api error %d: %s", e.StatusCode, e.Body)
}

func (e *APIError) HTTPStatus() int { return e.StatusCode }

// defaultModelCaps is the built-in capability matrix. The control plane
// loads the authoritative version from the model registry; this is the
// boot-time default the adapter uses when no registry override is set.
func defaultModelCaps(model string) ir.CapabilitySet {
	caps := ir.NewCapabilitySet(ir.CapStreaming, ir.CapTools, ir.CapParallelTools, ir.CapPromptCacheBreakpoints)
	switch {
	case strings.Contains(model, "claude-opus-4"),
		strings.Contains(model, "claude-sonnet-4"),
		strings.Contains(model, "claude-haiku-4"):
		caps.Add(ir.CapVision)
		caps.Add(ir.CapDocuments)
		caps.Add(ir.CapThinking)
		caps.Add(ir.CapCitations)
	case strings.Contains(model, "claude-3-5"),
		strings.Contains(model, "claude-3.5"):
		caps.Add(ir.CapVision)
	}
	return caps
}
