// Package openai implements the gateway's OpenAI Chat Completions
// ingress: a /v1/chat/completions HTTP handler that accepts the
// OpenAI wire format, parses to IR, dispatches via a Dispatcher, and
// renders the response back in OpenAI JSON or SSE.
package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/middleware/capability"
)

// MaxRequestBytes caps inbound request size.
const MaxRequestBytes = 8 << 20

// Dispatcher is the routing surface the ingress depends on.
type Dispatcher interface {
	Invoke(ctx context.Context, req *ir.Request) (*ir.Response, error)
	Stream(ctx context.Context, req *ir.Request) (<-chan ir.Event, error)
}

// Handler serves /v1/chat/completions.
type Handler struct {
	Dispatcher Dispatcher
}

func NewHandler(d Dispatcher) *Handler { return &Handler{Dispatcher: d} }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST only")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxRequestBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	req, err := parseRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if r.Header.Get(capability.DegradeHeader) == capability.DegradeAllow {
		if req.Metadata == nil {
			req.Metadata = map[string]string{}
		}
		req.Metadata[capability.DegradeMetadataKey] = capability.DegradeAllow
	}
	if req.Stream {
		h.serveStream(w, r.Context(), req)
		return
	}
	h.serveInvoke(w, r.Context(), req)
}

func (h *Handler) serveInvoke(w http.ResponseWriter, ctx context.Context, req *ir.Request) {
	resp, err := h.Dispatcher.Invoke(ctx, req)
	if err != nil {
		writeDispatchError(w, err)
		return
	}
	body, err := renderResponse(resp)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "render_error", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (h *Handler) serveStream(w http.ResponseWriter, ctx context.Context, req *ir.Request) {
	ch, err := h.Dispatcher.Stream(ctx, req)
	if err != nil {
		writeDispatchError(w, err)
		return
	}
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	if flusher != nil {
		flusher.Flush()
	}
	flushFn := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}
	egress := newStreamEgress(w, flushFn)
	for ev := range ch {
		if err := egress.project(ev); err != nil {
			// Best-effort emit an error frame; the stream is committed.
			_ = egress.project(&ir.ErrorEvt{Code: "render_error", Message: err.Error()})
			return
		}
	}
}

func writeDispatchError(w http.ResponseWriter, err error) {
	var mm *ir.CapabilityMismatch
	if errors.As(err, &mm) {
		body, _ := json.Marshal(map[string]any{
			"error": map[string]any{
				"type":            "capability_mismatch",
				"message":         mm.Error(),
				"requested_model": mm.RequestedModel,
				"resolved_alias":  mm.ResolvedAlias,
				"provider":        mm.Provider,
				"missing":         mm.Missing,
				"degrade_allowed": mm.DegradeAllowed,
				"degrade_header":  mm.DegradeHeader,
			},
		})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write(body)
		return
	}
	writeError(w, http.StatusBadGateway, "upstream_error", err.Error())
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{"type": code, "message": message},
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

var _ http.Handler = (*Handler)(nil)
