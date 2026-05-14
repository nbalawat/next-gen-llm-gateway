// Package anthropic implements the gateway's Anthropic Messages
// ingress: a /v1/messages HTTP handler that accepts the public
// Anthropic wire format, parses to the canonical IR, dispatches via a
// Provider, and renders the response back to Anthropic wire format
// (JSON or SSE).
package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/adapters"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/middleware/capability"
)

// MaxRequestBytes caps inbound request size to defend against DoS.
const MaxRequestBytes = 8 << 20 // 8 MiB

// Dispatcher is the minimal v1 routing surface. Real routing (alias
// resolution, failover) lives behind this interface and is implemented
// in internal/llm/router. For the first end-to-end slice the
// dispatcher is just a single Provider.
type Dispatcher interface {
	Invoke(ctx context.Context, req *ir.Request) (*ir.Response, error)
	Stream(ctx context.Context, req *ir.Request) (<-chan ir.Event, error)
}

// Handler is an http.Handler serving /v1/messages.
type Handler struct {
	Dispatcher Dispatcher
}

// NewHandler returns an http.Handler that mounts the Anthropic ingress.
func NewHandler(d Dispatcher) *Handler {
	return &Handler{Dispatcher: d}
}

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

	// HTTP header → IR metadata mapping for opt-in degrade.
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

	for ev := range ch {
		if err := renderEventOutbound(w, ev); err != nil {
			// We've already committed to the stream; best-effort emit an error frame.
			_ = renderEventOutbound(w, &ir.ErrorEvt{Code: "render_error", Message: err.Error()})
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// writeDispatchError maps dispatcher-layer errors to HTTP responses.
// CapabilityMismatch returns 422 with a structured body that includes
// the missing caps and the degrade-opt-in header instruction.
func writeDispatchError(w http.ResponseWriter, err error) {
	var mm *ir.CapabilityMismatch
	if errors.As(err, &mm) {
		body, _ := json.Marshal(map[string]any{
			"type": "error",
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
		"type":  "error",
		"error": map[string]any{"type": code, "message": message},
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// soleProviderDispatcher is the minimal v1 dispatcher: a Provider that
// also runs the capability check. Used by the cmd/llm-gateway binary
// during the first end-to-end slice; replaced when the real router
// lands.
type soleProviderDispatcher struct {
	p adapters.Provider
}

// NewSoleProviderDispatcher wraps a single Provider as a Dispatcher,
// running the capability check before delegating.
func NewSoleProviderDispatcher(p adapters.Provider) Dispatcher {
	return &soleProviderDispatcher{p: p}
}

func (d *soleProviderDispatcher) Invoke(ctx context.Context, req *ir.Request) (*ir.Response, error) {
	if err := capability.Check(req, d.p); err != nil {
		return nil, err
	}
	return d.p.Invoke(ctx, req)
}

func (d *soleProviderDispatcher) Stream(ctx context.Context, req *ir.Request) (<-chan ir.Event, error) {
	if err := capability.Check(req, d.p); err != nil {
		return nil, err
	}
	return d.p.Stream(ctx, req)
}

// Compile-time assertions.
var _ http.Handler = (*Handler)(nil)
