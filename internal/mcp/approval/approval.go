// Package approval implements the sensitive-tool approval workflow:
// when an MCP client invokes a tool flagged as sensitive in the
// registry, the dispatcher SUBMITs an approval request and BLOCKS
// until an approver responds via the control-plane API (or a
// configured webhook).
//
// The Store interface backs both the in-memory implementation shipped
// here (suitable for single-process v1) and a future Postgres+Redis
// implementation that survives gateway restarts.
package approval

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/tenant"
)

// Decision is the approver's verdict.
type Decision string

const (
	DecisionPending Decision = "pending"
	DecisionAllow   Decision = "allow"
	DecisionDeny    Decision = "deny"
	DecisionExpired Decision = "expired"
)

// Request is a pending approval record.
type Request struct {
	ID         string
	Tenant     string
	Actor      tenant.Actor
	ServerID   string
	Tool       string
	Args       map[string]any
	CreatedAt  time.Time
	ExpiresAt  time.Time
	Decision   Decision
	DecisionBy string
	DecisionAt time.Time
	Reason     string
}

// IsTerminal reports whether the decision has been recorded.
func (r *Request) IsTerminal() bool {
	return r.Decision != DecisionPending
}

// Store is the persistence layer.
type Store interface {
	Create(ctx context.Context, r Request) error
	Get(ctx context.Context, id string) (Request, error)
	Decide(ctx context.Context, id string, dec Decision, by, reason string) (Request, error)
	List(ctx context.Context, filter Filter) ([]Request, error)
	// Wait blocks until id is decided or ctx is cancelled.
	Wait(ctx context.Context, id string) (Request, error)
}

// Filter is a List filter; zero-value matches everything.
type Filter struct {
	Tenant    string
	Decision  Decision // "" matches any
	ServerID  string
	OnlyOpen  bool
}

// ErrNotFound for missing approvals.
var ErrNotFound = errors.New("approval: not found")
// ErrAlreadyDecided for double-decision attempts.
var ErrAlreadyDecided = errors.New("approval: already decided")

// MemoryStore is the in-memory implementation.
type MemoryStore struct {
	mu       sync.Mutex
	requests map[string]Request
	waiters  map[string]chan Request // ID -> waiter
}

// NewMemoryStore returns a fresh in-memory Store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		requests: map[string]Request{},
		waiters:  map[string]chan Request{},
	}
}

func (m *MemoryStore) Create(_ context.Context, r Request) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.requests[r.ID]; exists {
		return fmt.Errorf("approval: id %q already exists", r.ID)
	}
	if r.Decision == "" {
		r.Decision = DecisionPending
	}
	m.requests[r.ID] = r
	m.waiters[r.ID] = make(chan Request, 1)
	return nil
}

func (m *MemoryStore) Get(_ context.Context, id string) (Request, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.requests[id]
	if !ok {
		return Request{}, ErrNotFound
	}
	return r, nil
}

func (m *MemoryStore) Decide(_ context.Context, id string, dec Decision, by, reason string) (Request, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.requests[id]
	if !ok {
		return Request{}, ErrNotFound
	}
	if r.IsTerminal() {
		return r, ErrAlreadyDecided
	}
	r.Decision = dec
	r.DecisionBy = by
	r.DecisionAt = time.Now().UTC()
	r.Reason = reason
	m.requests[id] = r
	if ch, ok := m.waiters[id]; ok {
		ch <- r
		close(ch)
		delete(m.waiters, id)
	}
	return r, nil
}

// Wait blocks until the request is decided or ctx is cancelled.
// Used by the gateway dispatcher to suspend tool calls.
func (m *MemoryStore) Wait(ctx context.Context, id string) (Request, error) {
	m.mu.Lock()
	r, ok := m.requests[id]
	if !ok {
		m.mu.Unlock()
		return Request{}, ErrNotFound
	}
	if r.IsTerminal() {
		m.mu.Unlock()
		return r, nil
	}
	ch := m.waiters[id]
	m.mu.Unlock()

	if ch == nil {
		// Decided concurrently with our enter.
		return m.Get(ctx, id)
	}

	select {
	case r, open := <-ch:
		if !open {
			// Channel was closed without a value (shouldn't happen for
			// well-formed Decide); re-read state.
			return m.Get(ctx, id)
		}
		return r, nil
	case <-ctx.Done():
		// Mark as expired and clean up.
		m.mu.Lock()
		cur, ok := m.requests[id]
		if ok && !cur.IsTerminal() {
			cur.Decision = DecisionExpired
			cur.DecisionAt = time.Now().UTC()
			cur.Reason = "ctx expired"
			m.requests[id] = cur
			if w, ok := m.waiters[id]; ok {
				w <- cur
				close(w)
				delete(m.waiters, id)
			}
		}
		m.mu.Unlock()
		return Request{}, ctx.Err()
	}
}

func (m *MemoryStore) List(_ context.Context, f Filter) ([]Request, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Request
	for _, r := range m.requests {
		if f.Tenant != "" && r.Tenant != f.Tenant {
			continue
		}
		if f.ServerID != "" && r.ServerID != f.ServerID {
			continue
		}
		if f.OnlyOpen && r.IsTerminal() {
			continue
		}
		if f.Decision != "" && r.Decision != f.Decision {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}
