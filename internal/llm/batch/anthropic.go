package batch

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// AnthropicBatch implements ProviderBatch against Anthropic's
// Message Batches API. The adapter is independent of the chat-side
// anthropic.Adapter so this package has no dependency on adapter
// internals; the IR<->Anthropic translation lives here as a small
// inline helper.
type AnthropicBatch struct {
	APIKey     string
	BaseURL    string // default https://api.anthropic.com
	APIVersion string // default 2023-06-01
	HTTPClient *http.Client
	// ProviderName overrides Name() — useful if the service hosts more
	// than one Anthropic-shaped batch upstream (e.g. test + prod).
	ProviderName string
}

// NewAnthropicBatch returns a real Anthropic batch provider with
// sensible defaults.
func NewAnthropicBatch(apiKey, baseURL string) *AnthropicBatch {
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	return &AnthropicBatch{
		APIKey:     apiKey,
		BaseURL:    baseURL,
		APIVersion: "2023-06-01",
		HTTPClient: &http.Client{Timeout: 60 * time.Second},
	}
}

func (a *AnthropicBatch) Name() string {
	if a.ProviderName != "" {
		return a.ProviderName
	}
	return "anthropic-batch"
}

// Submit posts the requests to /v1/messages/batches and returns the
// upstream id.
func (a *AnthropicBatch) Submit(ctx context.Context, reqs []Request) (string, error) {
	wireReqs := make([]map[string]any, len(reqs))
	for i, r := range reqs {
		body, err := irToAnthropicBody(r.Params)
		if err != nil {
			return "", fmt.Errorf("batch anthropic: request %d: %w", i, err)
		}
		wireReqs[i] = map[string]any{
			"custom_id": r.CustomID,
			"params":    json.RawMessage(body),
		}
	}
	body, _ := json.Marshal(map[string]any{"requests": wireReqs})

	hr, err := a.newRequest(ctx, http.MethodPost, "/v1/messages/batches", body)
	if err != nil {
		return "", err
	}
	resp, err := a.HTTPClient.Do(hr)
	if err != nil {
		return "", fmt.Errorf("batch anthropic: submit do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return "", fmt.Errorf("batch anthropic: submit %d: %s", resp.StatusCode, errBody)
	}
	var w struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&w); err != nil {
		return "", err
	}
	if w.ID == "" {
		return "", fmt.Errorf("batch anthropic: empty id in response")
	}
	return w.ID, nil
}

// Poll fetches the batch state.
func (a *AnthropicBatch) Poll(ctx context.Context, upstreamID string) (PollResult, error) {
	hr, err := a.newRequest(ctx, http.MethodGet, "/v1/messages/batches/"+upstreamID, nil)
	if err != nil {
		return PollResult{}, err
	}
	resp, err := a.HTTPClient.Do(hr)
	if err != nil {
		return PollResult{}, fmt.Errorf("batch anthropic: poll do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return PollResult{}, fmt.Errorf("batch anthropic: poll %d: %s", resp.StatusCode, errBody)
	}
	var w struct {
		ProcessingStatus  string `json:"processing_status"`
		EndedAt           string `json:"ended_at"`
		ResultsURL        string `json:"results_url"`
		RequestCounts     struct {
			Processing int `json:"processing"`
			Succeeded  int `json:"succeeded"`
			Errored    int `json:"errored"`
			Canceled   int `json:"canceled"`
			Expired    int `json:"expired"`
		} `json:"request_counts"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&w); err != nil {
		return PollResult{}, err
	}
	pr := PollResult{
		SucceededCount: w.RequestCounts.Succeeded,
		ErroredCount:   w.RequestCounts.Errored,
	}
	switch w.ProcessingStatus {
	case "in_progress":
		pr.Status = JobInProgress
	case "canceling":
		pr.Status = JobCancelled
	case "ended":
		pr.Status = JobCompleted
	default:
		pr.Status = JobInProgress
	}
	return pr, nil
}

// Results fetches the JSONL results document.
func (a *AnthropicBatch) Results(ctx context.Context, upstreamID string) ([]Result, error) {
	hr, err := a.newRequest(ctx, http.MethodGet, "/v1/messages/batches/"+upstreamID+"/results", nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.HTTPClient.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("batch anthropic: results do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, fmt.Errorf("batch anthropic: results %d: %s", resp.StatusCode, errBody)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	var out []Result
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var w struct {
			CustomID string `json:"custom_id"`
			Result   struct {
				Type    string          `json:"type"` // "succeeded" | "errored" | "canceled" | "expired"
				Message json.RawMessage `json:"message,omitempty"`
				Error   struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error,omitempty"`
			} `json:"result"`
		}
		if err := json.Unmarshal(line, &w); err != nil {
			return nil, fmt.Errorf("batch anthropic: parse line: %w", err)
		}
		res := Result{CustomID: w.CustomID}
		switch w.Result.Type {
		case "succeeded":
			r, err := anthropicMessageToIR(w.Result.Message)
			if err != nil {
				res.Error = &Error{Type: "parse_error", Message: err.Error()}
			} else {
				res.Response = r
			}
		default:
			res.Error = &Error{
				Type:    w.Result.Error.Type,
				Message: w.Result.Error.Message,
			}
		}
		out = append(out, res)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (a *AnthropicBatch) newRequest(ctx context.Context, method, path string, body []byte) (*http.Request, error) {
	url := strings.TrimRight(a.BaseURL, "/") + path
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	hr, err := http.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return nil, err
	}
	if body != nil {
		hr.Header.Set("Content-Type", "application/json")
	}
	if a.APIKey != "" {
		hr.Header.Set("x-api-key", a.APIKey)
	}
	if a.APIVersion != "" {
		hr.Header.Set("anthropic-version", a.APIVersion)
	}
	// Batch-API beta header per Anthropic docs.
	hr.Header.Set("anthropic-beta", "message-batches-2024-09-24")
	return hr, nil
}

// Compile-time check.
var _ ProviderBatch = (*AnthropicBatch)(nil)
