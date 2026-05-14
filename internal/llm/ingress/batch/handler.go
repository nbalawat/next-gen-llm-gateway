// Package batch serves the gateway's /v1/messages/batches ingress —
// an Anthropic-shaped wire format. It accepts a batch submission,
// stores it via the batch.Service, and exposes status + results
// retrieval endpoints.
package batch

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	llmbatch "github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/batch"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/tenant"
)

// MaxRequestBytes caps inbound size.
const MaxRequestBytes = 16 << 20 // 16 MiB

// Handler holds the service plus optional defaults.
type Handler struct {
	Service *llmbatch.Service
	// DefaultProvider names which ProviderBatch the gateway dispatches
	// submissions to by default. The Anthropic wire shape implies an
	// Anthropic upstream; operators wiring the gateway choose the
	// concrete provider here.
	DefaultProvider string
}

func NewHandler(svc *llmbatch.Service, defaultProvider string) *Handler {
	return &Handler{Service: svc, DefaultProvider: defaultProvider}
}

// Mount installs the routes on the supplied mux.
func (h *Handler) Mount(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/messages/batches", h.create)
	mux.HandleFunc("GET /v1/messages/batches/{id}", h.status)
	mux.HandleFunc("GET /v1/messages/batches/{id}/results", h.results)
}

// ---- POST /v1/messages/batches ----

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxRequestBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read_error", err.Error())
		return
	}
	var wire struct {
		Requests []struct {
			CustomID string          `json:"custom_id"`
			Params   json.RawMessage `json:"params"`
		} `json:"requests"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if len(wire.Requests) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "at least one request required")
		return
	}
	requests := make([]llmbatch.Request, len(wire.Requests))
	for i, entry := range wire.Requests {
		if entry.CustomID == "" {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "custom_id required")
			return
		}
		req, err := anthropicWireToIR(entry.Params)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error",
				fmt.Sprintf("request %d: %v", i, err))
			return
		}
		requests[i] = llmbatch.Request{CustomID: entry.CustomID, Params: req}
	}

	actor := tenant.FromContext(r.Context())
	job, err := h.Service.Submit(r.Context(), h.DefaultProvider, actor, requests)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	writeBatchSummary(w, http.StatusOK, job)
}

// ---- GET /v1/messages/batches/{id} ----

func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "id required")
		return
	}
	job, err := h.Service.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, llmbatch.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "batch not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	writeBatchSummary(w, http.StatusOK, job)
}

// ---- GET /v1/messages/batches/{id}/results ----

func (h *Handler) results(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "id required")
		return
	}
	job, err := h.Service.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, llmbatch.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "batch not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	if !job.Status.IsTerminal() {
		writeError(w, http.StatusConflict, "not_ready",
			fmt.Sprintf("batch %s is %s; results not yet available", id, job.Status))
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	for _, res := range job.Results {
		entry := map[string]any{"custom_id": res.CustomID}
		if res.Error != nil {
			entry["result"] = map[string]any{
				"type": "errored",
				"error": map[string]any{
					"type":    res.Error.Type,
					"message": res.Error.Message,
				},
			}
		} else if res.Response != nil {
			entry["result"] = map[string]any{
				"type":    "succeeded",
				"message": res.Response,
			}
		} else {
			entry["result"] = map[string]any{"type": "expired"}
		}
		_ = enc.Encode(entry)
	}
}

// ---- helpers ----

// anthropicWireToIR decodes the inner Anthropic Messages params object
// into an ir.Request. We accept both string and array content forms.
func anthropicWireToIR(raw json.RawMessage) (*ir.Request, error) {
	var w struct {
		Model         string          `json:"model"`
		MaxTokens     *int            `json:"max_tokens,omitempty"`
		System        json.RawMessage `json:"system,omitempty"`
		Messages      []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Tools         []ir.ToolDef `json:"tools,omitempty"`
		Temperature   *float64     `json:"temperature,omitempty"`
		TopP          *float64     `json:"top_p,omitempty"`
		TopK          *int         `json:"top_k,omitempty"`
		StopSequences []string     `json:"stop_sequences,omitempty"`
		Metadata      map[string]string `json:"metadata,omitempty"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, fmt.Errorf("params: %w", err)
	}
	if w.Model == "" {
		return nil, errors.New("model required")
	}
	if len(w.Messages) == 0 {
		return nil, errors.New("messages required")
	}
	req := &ir.Request{
		Model:         w.Model,
		MaxTokens:     w.MaxTokens,
		Tools:         w.Tools,
		Temperature:   w.Temperature,
		TopP:          w.TopP,
		TopK:          w.TopK,
		StopSequences: w.StopSequences,
		Metadata:      w.Metadata,
		Capabilities:  ir.NewCapabilitySet(),
	}
	if len(w.System) > 0 {
		sys, err := decodeContent(w.System)
		if err != nil {
			return nil, fmt.Errorf("system: %w", err)
		}
		req.System = sys
	}
	for i, m := range w.Messages {
		role := ir.Role(m.Role)
		if !role.Valid() {
			return nil, fmt.Errorf("message %d: invalid role %q", i, m.Role)
		}
		content, err := decodeContent(m.Content)
		if err != nil {
			return nil, fmt.Errorf("message %d: %w", i, err)
		}
		req.Messages = append(req.Messages, ir.Message{Role: role, Content: content})
	}
	return req, nil
}

// decodeContent accepts string or array content shapes.
func decodeContent(raw json.RawMessage) (ir.Content, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case ' ', '\t', '\n', '\r':
			continue
		case '"':
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return nil, err
			}
			return ir.Content{&ir.TextBlock{Text: s}}, nil
		case '[':
			var c ir.Content
			if err := json.Unmarshal(raw, &c); err != nil {
				return nil, err
			}
			return c, nil
		}
	}
	return nil, errors.New("content must be string or array")
}

func writeBatchSummary(w http.ResponseWriter, status int, job llmbatch.Job) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":         job.ID,
		"type":       "message_batch",
		"processing_status": statusToWire(job.Status),
		"request_counts": map[string]int{
			"processing": job.RequestCount - job.SucceededCount - job.ErroredCount,
			"succeeded":  job.SucceededCount,
			"errored":    job.ErroredCount,
		},
		"created_at": job.CreatedAt.UTC().Format(time.RFC3339),
		"results_available": job.Status.IsTerminal(),
	})
}

func statusToWire(s llmbatch.JobStatus) string {
	switch s {
	case llmbatch.JobPending, llmbatch.JobSubmitted, llmbatch.JobInProgress:
		return "in_progress"
	case llmbatch.JobCompleted:
		return "ended"
	case llmbatch.JobCancelled:
		return "canceling"
	case llmbatch.JobExpired:
		return "expired"
	case llmbatch.JobFailed:
		return "failed"
	}
	return string(s)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	if w == nil {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"type": code, "message": message},
	})
}

// Compile-time interface check.
var _ http.Handler = http.HandlerFunc((&Handler{}).create)

// Reference io to silence unused-import worries if any code path is stripped.
var _ = io.Discard

// statusContains is a small string-helper retained for diagnostic logs.
func statusContains(s string, sub string) bool {
	return strings.Contains(s, sub)
}
