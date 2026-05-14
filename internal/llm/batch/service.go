package batch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/tenant"
)

// ProviderBatch is the contract a provider adapter implements to act
// as a batch backend. Each provider's batch API (Anthropic Message
// Batches, OpenAI Batch) maps onto these three operations.
type ProviderBatch interface {
	Name() string
	// Submit ships the requests to the provider and returns the
	// provider-assigned batch id.
	Submit(ctx context.Context, reqs []Request) (upstreamID string, err error)
	// Poll returns the current status and per-request counts.
	Poll(ctx context.Context, upstreamID string) (PollResult, error)
	// Results fetches the final per-request results. Only valid for
	// terminal upstream states (Status == JobCompleted).
	Results(ctx context.Context, upstreamID string) ([]Result, error)
}

// PollResult is the state of one upstream batch.
type PollResult struct {
	Status         JobStatus
	SucceededCount int
	ErroredCount   int
	Failure        string // top-level error, if Status == JobFailed
}

// Service ties a Store and a set of ProviderBatch implementations
// together. Callers submit a job; a background poller advances jobs
// through Submitted → InProgress → Completed.
type Service struct {
	Store        Store
	Providers    map[string]ProviderBatch
	PollInterval time.Duration
	Logger       *slog.Logger

	wg     sync.WaitGroup
	cancel context.CancelFunc
}

// NewService constructs a service. providers is indexed by Name().
func NewService(store Store, providers ...ProviderBatch) *Service {
	m := make(map[string]ProviderBatch, len(providers))
	for _, p := range providers {
		m[p.Name()] = p
	}
	return &Service{
		Store:        store,
		Providers:    m,
		PollInterval: 30 * time.Second,
		Logger:       slog.Default(),
	}
}

// Start begins the background poller.
func (s *Service) Start(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.wg.Add(1)
	go s.poller(ctx)
}

// Stop halts the poller and waits for it to drain.
func (s *Service) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	s.wg.Wait()
}

// Submit accepts a new job and immediately attempts to submit it to
// the upstream. If the upstream call fails, the job is stored as
// JobPending and the poller retries.
func (s *Service) Submit(ctx context.Context, provider string, actor tenant.Actor, reqs []Request) (Job, error) {
	if len(reqs) == 0 {
		return Job{}, errors.New("batch: at least one request required")
	}
	p, ok := s.Providers[provider]
	if !ok {
		return Job{}, fmt.Errorf("batch: provider %q not configured", provider)
	}
	now := time.Now().UTC()
	job := Job{
		ID:           NewJobID(),
		Tenant:       string(actor.Tenant),
		Actor:        actor,
		Provider:     provider,
		CreatedAt:    now,
		UpdatedAt:    now,
		Status:       JobPending,
		RequestCount: len(reqs),
		Requests:     reqs,
	}
	if err := s.Store.Create(ctx, job); err != nil {
		return Job{}, err
	}
	if upstreamID, err := p.Submit(ctx, reqs); err == nil {
		job.UpstreamBatchID = upstreamID
		job.Status = JobSubmitted
		_ = s.Store.Update(ctx, job)
	} else {
		s.Logger.Warn("batch submit failed; will retry via poller", "job", job.ID, "err", err)
	}
	return job, nil
}

// Get returns the current state of a job.
func (s *Service) Get(ctx context.Context, id string) (Job, error) {
	return s.Store.Get(ctx, id)
}

// poller drives jobs forward.
func (s *Service) poller(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(s.PollInterval)
	defer ticker.Stop()
	// Do an immediate pass on start.
	s.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tick(ctx)
		}
	}
}

func (s *Service) tick(ctx context.Context) {
	jobs, err := s.Store.OpenJobs(ctx)
	if err != nil {
		s.Logger.Warn("batch poll: openjobs", "err", err)
		return
	}
	for _, job := range jobs {
		if err := s.advance(ctx, job); err != nil {
			s.Logger.Warn("batch advance", "job", job.ID, "err", err)
		}
	}
}

func (s *Service) advance(ctx context.Context, job Job) error {
	p, ok := s.Providers[job.Provider]
	if !ok {
		// Provider was removed; mark failed.
		job.Status = JobFailed
		job.LastError = "provider " + job.Provider + " not configured"
		return s.Store.Update(ctx, job)
	}

	// Submit if still pending.
	if job.Status == JobPending {
		upstreamID, err := p.Submit(ctx, job.Requests)
		if err != nil {
			return err
		}
		job.UpstreamBatchID = upstreamID
		job.Status = JobSubmitted
		return s.Store.Update(ctx, job)
	}

	if job.UpstreamBatchID == "" {
		return errors.New("upstream id missing for non-pending job")
	}

	// Poll status.
	pr, err := p.Poll(ctx, job.UpstreamBatchID)
	if err != nil {
		return err
	}
	job.Status = pr.Status
	job.SucceededCount = pr.SucceededCount
	job.ErroredCount = pr.ErroredCount
	if pr.Failure != "" {
		job.LastError = pr.Failure
	}

	// Fetch results when complete.
	if pr.Status == JobCompleted {
		results, err := p.Results(ctx, job.UpstreamBatchID)
		if err != nil {
			return err
		}
		job.Results = results
	}

	return s.Store.Update(ctx, job)
}
