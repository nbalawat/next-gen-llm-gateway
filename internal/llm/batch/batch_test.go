package batch

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/tenant"
)

// scriptedProvider returns programmed Submit/Poll/Results responses on
// successive calls. This is not a "fake provider" in the LLM sense —
// it implements the small ProviderBatch contract for testing the
// Service state machine. Each method is a real Go func call; nothing
// is mocked or intercepted.
type scriptedProvider struct {
	mu sync.Mutex

	submitID    string
	submitErr   error
	submitCount int32

	pollSeq      []PollResult
	pollIdx      int32
	resultsValue []Result
}

func (s *scriptedProvider) Name() string { return "scripted" }

func (s *scriptedProvider) Submit(_ context.Context, reqs []Request) (string, error) {
	atomic.AddInt32(&s.submitCount, 1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.submitErr != nil {
		return "", s.submitErr
	}
	return s.submitID, nil
}

func (s *scriptedProvider) Poll(_ context.Context, _ string) (PollResult, error) {
	i := atomic.AddInt32(&s.pollIdx, 1) - 1
	s.mu.Lock()
	defer s.mu.Unlock()
	if int(i) >= len(s.pollSeq) {
		return s.pollSeq[len(s.pollSeq)-1], nil
	}
	return s.pollSeq[i], nil
}

func (s *scriptedProvider) Results(_ context.Context, _ string) ([]Result, error) {
	return s.resultsValue, nil
}

func TestMemoryStore_CRUD(t *testing.T) {
	store := NewMemoryStore()
	ctx := context.Background()
	j := Job{ID: "j1", Status: JobPending, CreatedAt: time.Now()}
	if err := store.Create(ctx, j); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := store.Get(ctx, "j1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != JobPending {
		t.Errorf("status: %q", got.Status)
	}
	got.Status = JobCompleted
	if err := store.Update(ctx, got); err != nil {
		t.Fatalf("update: %v", err)
	}
	g2, _ := store.Get(ctx, "j1")
	if g2.Status != JobCompleted {
		t.Errorf("after update: %q", g2.Status)
	}
	if _, err := store.Get(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound, got %v", err)
	}
}

func TestService_SubmitMarksSubmitted(t *testing.T) {
	store := NewMemoryStore()
	prov := &scriptedProvider{submitID: "msgbatch_X"}
	svc := NewService(store, prov)

	actor := tenant.Actor{Tenant: "acme"}
	job, err := svc.Submit(context.Background(), "scripted", actor, []Request{
		{CustomID: "r1", Params: &ir.Request{Model: "m"}},
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if job.Status != JobSubmitted || job.UpstreamBatchID != "msgbatch_X" {
		t.Errorf("after submit: %+v", job)
	}
}

func TestService_SubmitErrorKeepsPending(t *testing.T) {
	store := NewMemoryStore()
	prov := &scriptedProvider{submitErr: errors.New("temporarily down")}
	svc := NewService(store, prov)

	job, err := svc.Submit(context.Background(), "scripted", tenant.Actor{}, []Request{
		{CustomID: "r1", Params: &ir.Request{Model: "m"}},
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if job.Status != JobPending {
		t.Errorf("expected pending after submit failure, got %q", job.Status)
	}
}

func TestService_PollerAdvancesToCompletion(t *testing.T) {
	store := NewMemoryStore()
	prov := &scriptedProvider{
		submitID: "msgbatch_Y",
		pollSeq: []PollResult{
			{Status: JobInProgress},
			{Status: JobInProgress, SucceededCount: 1},
			{Status: JobCompleted, SucceededCount: 2, ErroredCount: 0},
		},
		resultsValue: []Result{
			{CustomID: "r1", Response: &ir.Response{ID: "rsp1"}},
			{CustomID: "r2", Response: &ir.Response{ID: "rsp2"}},
		},
	}
	svc := NewService(store, prov)
	svc.PollInterval = 25 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	svc.Start(ctx)
	t.Cleanup(func() { cancel(); svc.Stop() })

	job, _ := svc.Submit(context.Background(), "scripted", tenant.Actor{}, []Request{
		{CustomID: "r1", Params: &ir.Request{Model: "m"}},
		{CustomID: "r2", Params: &ir.Request{Model: "m"}},
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got, _ := svc.Get(context.Background(), job.ID)
		if got.Status == JobCompleted {
			if len(got.Results) != 2 {
				t.Fatalf("results: %+v", got.Results)
			}
			if got.SucceededCount != 2 {
				t.Errorf("succeeded count: %d", got.SucceededCount)
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("job did not reach completion")
}

func TestService_PollerRetriesPending(t *testing.T) {
	store := NewMemoryStore()
	prov := &scriptedProvider{
		submitErr: errors.New("initial failure"),
		pollSeq:   []PollResult{{Status: JobCompleted, SucceededCount: 1}},
	}
	svc := NewService(store, prov)
	svc.PollInterval = 25 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	svc.Start(ctx)
	t.Cleanup(func() { cancel(); svc.Stop() })

	// First submit fails — job stays pending.
	job, _ := svc.Submit(context.Background(), "scripted", tenant.Actor{},
		[]Request{{CustomID: "r1", Params: &ir.Request{Model: "m"}}})
	if job.Status != JobPending {
		t.Fatalf("expected pending, got %q", job.Status)
	}

	// Now flip the provider to succeed; the poller should pick the job
	// up and advance it.
	prov.mu.Lock()
	prov.submitErr = nil
	prov.submitID = "msgbatch_Z"
	prov.mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got, _ := svc.Get(context.Background(), job.ID)
		if got.Status == JobCompleted {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("retried submit did not complete")
}

func TestList_FiltersByTenant(t *testing.T) {
	store := NewMemoryStore()
	_ = store.Create(context.Background(), Job{ID: "a", Tenant: "acme", CreatedAt: time.Now()})
	_ = store.Create(context.Background(), Job{ID: "b", Tenant: "globex", CreatedAt: time.Now()})
	_ = store.Create(context.Background(), Job{ID: "c", Tenant: "acme", CreatedAt: time.Now()})

	got, _ := store.List(context.Background(), Filter{Tenant: "acme"})
	if len(got) != 2 {
		t.Errorf("acme count: %d", len(got))
	}
}
