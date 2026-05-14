// Package audit implements a tamper-evident append-only event log.
//
// Each appended Event carries a SHA-256 chain pointer to the previous
// event; tampering with any past entry breaks the chain and is
// detected by Verify. The Sink interface allows multiple backends
// (in-memory for tests, Postgres for production, NDJSON file for cold
// export) without changing the event schema or chain rules.
//
// PII handling: by default, no raw request or response body is written
// to audit; only structured metadata, token counts, policy decisions
// and content-block hashes. Bodies must be opted in per-tenant for
// legal-hold tiers.
package audit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/tenant"
)

// Outcome categorizes a request's terminal state.
type Outcome string

const (
	OutcomeOK              Outcome = "ok"
	OutcomeCapabilityRefused Outcome = "capability_refused"
	OutcomeQuotaExceeded   Outcome = "quota_exceeded"
	OutcomePolicyDenied    Outcome = "policy_denied"
	OutcomeUpstreamError   Outcome = "upstream_error"
	OutcomeRedacted        Outcome = "redacted"
	OutcomeApprovalDenied  Outcome = "approval_denied"
	OutcomeTimeout         Outcome = "timeout"
	OutcomeClientCancelled Outcome = "client_cancelled"
)

// Event is one audit row. Field ordering is significant: it determines
// the canonical bytes that feed the hash chain.
type Event struct {
	Seq         uint64         `json:"seq"`
	OccurredAt  time.Time      `json:"occurred_at"`
	RequestID   string         `json:"request_id"`
	Tenant      string         `json:"tenant"`
	ActorWorkload string       `json:"actor_workload,omitempty"`
	ActorUser    string        `json:"actor_user,omitempty"`
	ActorAgent   string        `json:"actor_agent,omitempty"`
	Route        string        `json:"route"`
	ModelAlias   string        `json:"model_alias,omitempty"`
	ResolvedProvider string    `json:"resolved_provider,omitempty"`
	ResolvedModel string       `json:"resolved_model,omitempty"`
	Capabilities []string      `json:"capabilities,omitempty"`
	PolicyDecisions []string   `json:"policy_decisions,omitempty"`
	Redactions   []string      `json:"redactions,omitempty"`
	InputTokens  int           `json:"input_tokens,omitempty"`
	OutputTokens int           `json:"output_tokens,omitempty"`
	CostUSDMicros int64        `json:"cost_usd_micros,omitempty"` // micro-USD = 1e-6 USD
	LatencyMillis int64        `json:"latency_ms,omitempty"`
	Outcome      Outcome       `json:"outcome"`
	ErrorMessage string        `json:"error_message,omitempty"`
	BodyDigest   string        `json:"body_digest,omitempty"`  // SHA-256 of the redacted IR body, hex
	PrevHash     string        `json:"prev_hash"`
	Hash         string        `json:"hash"`
}

// Sink is an audit backend.
type Sink interface {
	// Append writes one event. The implementation populates Seq,
	// PrevHash, and Hash; the caller MAY pre-fill PrevHash/Hash but they
	// will be overwritten. Returns the stored copy.
	Append(ctx context.Context, ev Event) (Event, error)

	// Read returns events in sequence order. start and limit support
	// pagination; pass start=0 and limit=0 for "all".
	Read(ctx context.Context, start uint64, limit int) ([]Event, error)

	// Verify walks the chain and returns the first integrity error, or
	// nil if the chain is intact.
	Verify(ctx context.Context) error

	// Len returns the current number of events. Used by tests.
	Len(ctx context.Context) (int, error)
}

// MemorySink is an in-memory Sink suitable for tests and small dev workloads.
type MemorySink struct {
	mu     sync.RWMutex
	events []Event
}

// NewMemorySink returns a fresh empty Sink.
func NewMemorySink() *MemorySink { return &MemorySink{} }

func (m *MemorySink) Append(_ context.Context, ev Event) (Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prev := zeroHash
	if n := len(m.events); n > 0 {
		prev = m.events[n-1].Hash
	}
	ev.Seq = uint64(len(m.events)) + 1
	ev.PrevHash = prev
	hash, err := chainHash(ev)
	if err != nil {
		return Event{}, err
	}
	ev.Hash = hash
	m.events = append(m.events, ev)
	return ev, nil
}

func (m *MemorySink) Read(_ context.Context, start uint64, limit int) ([]Event, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if start > uint64(len(m.events)) {
		return nil, nil
	}
	end := len(m.events)
	if limit > 0 && int(start)+limit < end {
		end = int(start) + limit
	}
	out := make([]Event, end-int(start))
	copy(out, m.events[start:end])
	return out, nil
}

func (m *MemorySink) Len(_ context.Context) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.events), nil
}

func (m *MemorySink) Verify(_ context.Context) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	prev := zeroHash
	for i, ev := range m.events {
		if ev.PrevHash != prev {
			return fmt.Errorf("audit: chain break at seq=%d: prev_hash mismatch", ev.Seq)
		}
		want, err := chainHash(ev)
		if err != nil {
			return err
		}
		if want != ev.Hash {
			return fmt.Errorf("audit: chain break at seq=%d (index=%d): hash mismatch", ev.Seq, i)
		}
		prev = ev.Hash
	}
	return nil
}

const zeroHash = "0000000000000000000000000000000000000000000000000000000000000000"

// chainHash computes SHA-256 over the deterministic JSON of the event
// with its Hash field zeroed out (the chain pointer Hash itself can't
// be part of its own input).
func chainHash(ev Event) (string, error) {
	ev.Hash = ""
	// Use json.Marshal: Go's stdlib serializes struct fields in declared
	// order, which is what we want for a stable hash input.
	b, err := json.Marshal(ev)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// Recorder is a high-level helper that builds Events for the LLM
// request lifecycle and writes them to a Sink. It owns no state apart
// from a Sink reference.
type Recorder struct {
	Sink Sink
}

func NewRecorder(s Sink) *Recorder { return &Recorder{Sink: s} }

// RequestStart returns an Event prefilled with actor, tenant, route,
// and timestamp. The caller adds outcome-specific fields and calls
// Recorder.Record.
func (r *Recorder) RequestStart(ctx context.Context, requestID, route string) Event {
	a := tenant.FromContext(ctx)
	return Event{
		OccurredAt: time.Now().UTC(),
		RequestID:  requestID,
		Tenant:     string(a.Tenant),
		ActorWorkload: a.Workload.ID,
		ActorUser:    a.User.ID,
		ActorAgent:   a.Agent.ID,
		Route:        route,
		Outcome:      OutcomeOK,
	}
}

// BodyDigestHeader extracts a per-request identifier from the standard
// X-Request-Id header. Used by the main binary's audit wrapper.
func BodyDigestHeader(r *http.Request) string {
	if r == nil {
		return ""
	}
	return r.Header.Get("X-Request-Id")
}

// PopulateRequest copies the routing-relevant fields from an IR Request
// onto the event. Body content is NOT copied; only the structured metadata.
func PopulateRequest(ev *Event, req *ir.Request) {
	if req == nil {
		return
	}
	ev.ModelAlias = req.Model
	if len(req.Capabilities) > 0 {
		ev.Capabilities = make([]string, 0, len(req.Capabilities))
		for c := range req.Capabilities {
			ev.Capabilities = append(ev.Capabilities, string(c))
		}
		sort.Strings(ev.Capabilities)
	}
}

// PopulateResponse stamps the usage and resolved-provider details.
func PopulateResponse(ev *Event, resolvedProvider, resolvedModel string, resp *ir.Response) {
	ev.ResolvedProvider = resolvedProvider
	ev.ResolvedModel = resolvedModel
	if resp != nil && resp.Usage != nil {
		ev.InputTokens = resp.Usage.InputTokens
		ev.OutputTokens = resp.Usage.OutputTokens
	}
}

// SetError marks the event as a failure with classification.
func SetError(ev *Event, outcome Outcome, err error) {
	ev.Outcome = outcome
	if err != nil {
		ev.ErrorMessage = err.Error()
	}
}

// Record finalizes and appends the event.
func (r *Recorder) Record(ctx context.Context, ev Event) (Event, error) {
	if r.Sink == nil {
		return Event{}, errors.New("audit: no Sink configured")
	}
	return r.Sink.Append(ctx, ev)
}

// BodyDigest returns the canonical SHA-256 hex digest of an arbitrary
// JSON-serializable value, suitable for ev.BodyDigest. Use with the
// redacted IR (post-PII filter) so the audit log never carries raw PII.
func BodyDigest(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}
