// Package router resolves logical model aliases against the registry,
// dispatches to provider adapters, and implements the failover state
// machine (connection / 5xx / 429 / TTFT / capability gap), with
// commit-on-first-token semantics for streaming.
package router

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sync"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/adapters"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/middleware/capability"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/registry"
)

const (
	defaultTTFTBudget = 10 * time.Second
	// preCommitBufferLimit caps the number of IR events the router holds
	// while waiting for the first BlockDelta. If reached without a
	// BlockDelta, the router commits anyway to avoid memory bloat.
	preCommitBufferLimit = 256
)

// Router implements the Dispatcher contract used by the ingress
// packages. It is safe for concurrent use.
type Router struct {
	reg        registry.Registry
	providers  map[string]adapters.Provider
	ttftBudget time.Duration
	mu         sync.RWMutex
}

// New constructs a Router. providers are indexed by their Name().
func New(reg registry.Registry, providers ...adapters.Provider) *Router {
	m := make(map[string]adapters.Provider, len(providers))
	for _, p := range providers {
		m[p.Name()] = p
	}
	return &Router{
		reg:        reg,
		providers:  m,
		ttftBudget: defaultTTFTBudget,
	}
}

// SetTTFTBudget changes the time-to-first-token budget that triggers
// pre-commit failover. Mostly used by tests.
func (r *Router) SetTTFTBudget(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ttftBudget = d
}

func (r *Router) ttft() time.Duration {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.ttftBudget
}

// Invoke runs a non-streaming request, failing over across the alias's
// resolution list per the agreed retry rules.
func (r *Router) Invoke(ctx context.Context, req *ir.Request) (*ir.Response, error) {
	resolutions, err := r.resolve(req.Model)
	if err != nil {
		return nil, err
	}
	if len(resolutions) == 0 {
		return nil, fmt.Errorf("router: no resolutions for model %q", req.Model)
	}
	alias := req.Model
	var firstCapErr *ir.CapabilityMismatch
	var lastNonCapErr error
	for _, res := range resolutions {
		provider, ok := r.providers[res.Provider]
		if !ok {
			lastNonCapErr = fmt.Errorf("router: provider %q not registered", res.Provider)
			continue
		}
		local := cloneRequest(req)
		local.Model = res.Model
		if err := r.checkCapability(alias, local, provider, res); err != nil {
			var mm *ir.CapabilityMismatch
			if errors.As(err, &mm) {
				if firstCapErr == nil {
					firstCapErr = mm
				}
				continue
			}
			lastNonCapErr = err
			continue
		}
		resp, err := provider.Invoke(ctx, local)
		if err == nil {
			return resp, nil
		}
		lastNonCapErr = err
		if !isRetryable(err) {
			return nil, err
		}
	}
	if lastNonCapErr != nil {
		return nil, lastNonCapErr
	}
	if firstCapErr != nil {
		return nil, firstCapErr
	}
	return nil, fmt.Errorf("router: all resolutions exhausted")
}

// Stream runs a streaming request with commit-on-first-token semantics.
// All events are buffered server-side until the first ir.BlockDeltaEvt
// arrives, at which point the buffer is flushed to the caller and the
// router commits to that provider. Errors before commit trigger
// failover; errors after commit are propagated to the caller.
func (r *Router) Stream(ctx context.Context, req *ir.Request) (<-chan ir.Event, error) {
	resolutions, err := r.resolve(req.Model)
	if err != nil {
		return nil, err
	}
	if len(resolutions) == 0 {
		return nil, fmt.Errorf("router: no resolutions for model %q", req.Model)
	}
	out := make(chan ir.Event, 16)
	go r.streamLoop(ctx, req, resolutions, out)
	return out, nil
}

func (r *Router) resolve(model string) ([]registry.Resolution, error) {
	if r.reg == nil {
		// No registry — treat the model id as a passthrough for a
		// concrete provider key. The map is provider→provider so we
		// can't pick one; this is the "no registry" misconfiguration.
		return nil, fmt.Errorf("router: no registry configured")
	}
	entry, err := r.reg.Resolve(model)
	if err != nil {
		if errors.Is(err, registry.ErrAliasNotFound) {
			return nil, fmt.Errorf("router: %w (model=%q)", err, model)
		}
		return nil, err
	}
	return entry.Resolutions, nil
}

func (r *Router) checkCapability(alias string, req *ir.Request, p adapters.Provider, res registry.Resolution) error {
	if len(req.Capabilities) == 0 {
		return nil
	}
	declared := p.Capabilities(res.Model)
	if r.reg != nil {
		if override, ok := r.reg.CapsOverride(alias, res.Provider, res.Model); ok {
			declared = override
		}
	}
	missing := req.Capabilities.Missing(declared)
	if len(missing) == 0 {
		return nil
	}
	if req.Metadata[capability.DegradeMetadataKey] == capability.DegradeAllow {
		return nil
	}
	return &ir.CapabilityMismatch{
		RequestedModel: alias,
		ResolvedAlias:  alias,
		Provider:       res.Provider,
		Missing:        missing,
		DegradeAllowed: true,
		DegradeHeader:  capability.DegradeHeader,
	}
}

func (r *Router) streamLoop(parentCtx context.Context, req *ir.Request, resolutions []registry.Resolution, out chan<- ir.Event) {
	defer close(out)

	alias := req.Model
	var firstCapErr *ir.CapabilityMismatch
	var lastErr error

	for _, res := range resolutions {
		provider, ok := r.providers[res.Provider]
		if !ok {
			lastErr = fmt.Errorf("router: provider %q not registered", res.Provider)
			continue
		}
		local := cloneRequest(req)
		local.Model = res.Model
		if err := r.checkCapability(alias, local, provider, res); err != nil {
			var mm *ir.CapabilityMismatch
			if errors.As(err, &mm) {
				if firstCapErr == nil {
					firstCapErr = mm
				}
				continue
			}
			lastErr = err
			continue
		}
		committed, err := r.attemptStream(parentCtx, local, provider, out)
		if committed {
			// stream completed (success or mid-stream error); the channel
			// has been drained into out. Nothing else for the router to do.
			return
		}
		if err != nil {
			lastErr = err
			if !isRetryable(err) {
				select {
				case out <- &ir.ErrorEvt{Code: "upstream_error", Message: err.Error()}:
				case <-parentCtx.Done():
				}
				return
			}
		}
		// pre-commit failure — try next resolution
	}

	// All resolutions exhausted.
	msg := "upstream resolutions exhausted"
	if lastErr != nil {
		msg = lastErr.Error()
	} else if firstCapErr != nil {
		msg = firstCapErr.Error()
	}
	select {
	case out <- &ir.ErrorEvt{Code: "upstream_exhausted", Message: msg}:
	case <-parentCtx.Done():
	}
}

// attemptStream drives one provider attempt. Returns (committed, err).
// If committed=true the stream has been fully drained to out and no
// further failover is possible. If committed=false and err is set, the
// router should try the next resolution (subject to retryability).
func (r *Router) attemptStream(parentCtx context.Context, req *ir.Request, provider adapters.Provider, out chan<- ir.Event) (committed bool, err error) {
	streamCtx, cancel := context.WithCancel(parentCtx)
	// We must NOT defer cancel() unconditionally: if we commit, the
	// goroutine that owns the provider stream is still active and
	// depends on streamCtx. Instead, cancel on failure and let the
	// committed path leak the cancellation up to ctx.Done().

	ch, err := provider.Stream(streamCtx, req)
	if err != nil {
		cancel()
		return false, err
	}

	ttftTimer := time.NewTimer(r.ttft())
	defer ttftTimer.Stop()

	buffer := make([]ir.Event, 0, 8)

	for {
		select {
		case ev, open := <-ch:
			if !open {
				cancel()
				return false, fmt.Errorf("router: %w", errStreamEnded)
			}
			if errEv, ok := ev.(*ir.ErrorEvt); ok {
				cancel()
				drain(ch)
				return false, fmt.Errorf("upstream stream error: %s", errEv.Message)
			}
			buffer = append(buffer, ev)
			_, isDelta := ev.(*ir.BlockDeltaEvt)
			if isDelta || len(buffer) >= preCommitBufferLimit {
				if !ttftTimer.Stop() {
					select {
					case <-ttftTimer.C:
					default:
					}
				}
				// Commit.
				for _, e := range buffer {
					if !sendEvent(parentCtx, out, e) {
						cancel()
						return true, nil
					}
				}
				return true, forwardRest(parentCtx, ch, out, cancel)
			}
		case <-ttftTimer.C:
			cancel()
			drain(ch)
			return false, fmt.Errorf("router: %w", errTTFT)
		case <-parentCtx.Done():
			cancel()
			drain(ch)
			return false, parentCtx.Err()
		}
	}
}

func forwardRest(parentCtx context.Context, ch <-chan ir.Event, out chan<- ir.Event, cancel context.CancelFunc) error {
	defer cancel()
	for ev := range ch {
		if !sendEvent(parentCtx, out, ev) {
			return nil
		}
	}
	return nil
}

func sendEvent(ctx context.Context, out chan<- ir.Event, ev ir.Event) bool {
	select {
	case out <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

func drain(ch <-chan ir.Event) {
	for range ch {
	}
}

func cloneRequest(r *ir.Request) *ir.Request {
	c := *r
	if r.Metadata != nil {
		c.Metadata = make(map[string]string, len(r.Metadata))
		for k, v := range r.Metadata {
			c.Metadata[k] = v
		}
	}
	return &c
}

// isRetryable classifies whether the router should try the next
// resolution after this error. Network errors and HTTP 5xx/408/429 are
// retryable; everything else (4xx, parse errors, capability mismatches
// — though those are handled separately) is not.
func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	var httpErr adapters.HTTPStatusError
	if errors.As(err, &httpErr) {
		s := httpErr.HTTPStatus()
		return s >= 500 || s == 408 || s == 425 || s == 429
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	// TTFT timeout and similar router-emitted errors.
	if errors.Is(err, errTTFT) || errors.Is(err, errStreamEnded) {
		return true
	}
	return false
}

// Sentinel errors for retryability classification. The router emits
// these via fmt.Errorf with wrapping where appropriate.
var (
	errTTFT        = errors.New("ttft timeout")
	errStreamEnded = errors.New("stream ended early")
)
