// Package batch implements asynchronous LLM batch processing on top
// of provider batch APIs (Anthropic Message Batches, OpenAI Batch).
// Submissions are persisted via the Store interface; a background
// poller updates job state until completion; results are addressable
// by gateway-side job id.
package batch

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/tenant"
)

// JobStatus mirrors the upstream batch lifecycle plus a "pending" state
// that represents jobs accepted by the gateway but not yet submitted to
// the provider.
type JobStatus string

const (
	JobPending    JobStatus = "pending"
	JobSubmitted  JobStatus = "submitted"
	JobInProgress JobStatus = "in_progress"
	JobCompleted  JobStatus = "completed"
	JobFailed     JobStatus = "failed"
	JobCancelled  JobStatus = "cancelled"
	JobExpired    JobStatus = "expired"
)

// IsTerminal reports whether the job's state will no longer change.
func (s JobStatus) IsTerminal() bool {
	switch s {
	case JobCompleted, JobFailed, JobCancelled, JobExpired:
		return true
	}
	return false
}

// Request is one entry in a batch — a normal LLM request with a
// caller-supplied custom id so results can be correlated.
type Request struct {
	CustomID string
	Params   *ir.Request
}

// Result is one entry in the results stream.
type Result struct {
	CustomID string
	Response *ir.Response // populated on success
	Error    *Error       // populated on per-request failure
}

// Error is a per-request error from the provider's batch results.
type Error struct {
	Type    string
	Message string
}

// Job is the gateway-side state for one batch submission.
type Job struct {
	ID              string
	Tenant          string
	Actor           tenant.Actor
	Provider        string
	UpstreamBatchID string // provider-assigned id (e.g. "msgbatch_01…")
	CreatedAt       time.Time
	UpdatedAt       time.Time
	Status          JobStatus
	RequestCount   int
	SucceededCount int
	ErroredCount   int
	Requests       []Request // input
	Results        []Result  // populated when terminal
	LastError      string    // top-level failure message, if any
}

// Filter is for List queries; zero-value matches everything.
type Filter struct {
	Tenant     string
	Status     JobStatus
	OnlyOpen   bool
	BeforeTime time.Time
}

// ErrNotFound is returned by Store.Get for unknown ids.
var ErrNotFound = errors.New("batch: not found")

// Store is the persistence interface — memory and Postgres
// implementations behave identically as far as the Service cares.
type Store interface {
	Create(ctx context.Context, job Job) error
	Get(ctx context.Context, id string) (Job, error)
	Update(ctx context.Context, job Job) error
	List(ctx context.Context, f Filter) ([]Job, error)
	// OpenJobs returns jobs that still need polling (non-terminal).
	OpenJobs(ctx context.Context) ([]Job, error)
}

// MemoryStore is the in-memory implementation. Safe for concurrent use.
type MemoryStore struct {
	mu   sync.RWMutex
	jobs map[string]Job
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{jobs: map[string]Job{}}
}

func (m *MemoryStore) Create(_ context.Context, j Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.jobs[j.ID]; exists {
		return errors.New("batch: id already exists: " + j.ID)
	}
	m.jobs[j.ID] = j
	return nil
}

func (m *MemoryStore) Get(_ context.Context, id string) (Job, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	j, ok := m.jobs[id]
	if !ok {
		return Job{}, ErrNotFound
	}
	return j, nil
}

func (m *MemoryStore) Update(_ context.Context, j Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.jobs[j.ID]; !ok {
		return ErrNotFound
	}
	j.UpdatedAt = time.Now().UTC()
	m.jobs[j.ID] = j
	return nil
}

func (m *MemoryStore) List(_ context.Context, f Filter) ([]Job, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Job
	for _, j := range m.jobs {
		if f.Tenant != "" && j.Tenant != f.Tenant {
			continue
		}
		if f.Status != "" && j.Status != f.Status {
			continue
		}
		if f.OnlyOpen && j.Status.IsTerminal() {
			continue
		}
		if !f.BeforeTime.IsZero() && !j.CreatedAt.Before(f.BeforeTime) {
			continue
		}
		out = append(out, j)
	}
	sort.Slice(out, func(i, jj int) bool { return out[i].CreatedAt.Before(out[jj].CreatedAt) })
	return out, nil
}

func (m *MemoryStore) OpenJobs(ctx context.Context) ([]Job, error) {
	return m.List(ctx, Filter{OnlyOpen: true})
}

// NewJobID returns a hex-encoded cryptographically random id.
func NewJobID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "batch_" + hex.EncodeToString(b[:])
}
