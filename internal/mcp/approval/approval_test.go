package approval

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCreate_AndGet(t *testing.T) {
	s := NewMemoryStore()
	req := Request{
		ID:        "req-1",
		Tenant:    "acme",
		ServerID:  "pg",
		Tool:      "write_row",
		CreatedAt: time.Now(),
	}
	if err := s.Create(context.Background(), req); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := s.Get(context.Background(), "req-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Tool != "write_row" {
		t.Errorf("tool: %q", got.Tool)
	}
	if got.Decision != DecisionPending {
		t.Errorf("new request should be pending, got %q", got.Decision)
	}
}

func TestDecide_AllowResumesWaiter(t *testing.T) {
	s := NewMemoryStore()
	_ = s.Create(context.Background(), Request{ID: "x", ServerID: "pg", Tool: "write_row"})

	got := make(chan Request, 1)
	go func() {
		r, err := s.Wait(context.Background(), "x")
		if err == nil {
			got <- r
		}
	}()
	time.Sleep(20 * time.Millisecond) // let goroutine block

	if _, err := s.Decide(context.Background(), "x", DecisionAllow, "alice", "looks good"); err != nil {
		t.Fatalf("decide: %v", err)
	}

	select {
	case r := <-got:
		if r.Decision != DecisionAllow || r.DecisionBy != "alice" {
			t.Errorf("waiter result: %+v", r)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("waiter never unblocked")
	}
}

func TestDecide_DenyResumesWaiter(t *testing.T) {
	s := NewMemoryStore()
	_ = s.Create(context.Background(), Request{ID: "y", ServerID: "pg", Tool: "drop_table"})
	go func() { _, _ = s.Decide(context.Background(), "y", DecisionDeny, "bob", "no") }()
	r, err := s.Wait(context.Background(), "y")
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if r.Decision != DecisionDeny {
		t.Errorf("decision: %q", r.Decision)
	}
}

func TestWait_RespectsContextDeadline(t *testing.T) {
	s := NewMemoryStore()
	_ = s.Create(context.Background(), Request{ID: "z"})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := s.Wait(ctx, "z")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	// Request should now be marked expired.
	r, _ := s.Get(context.Background(), "z")
	if r.Decision != DecisionExpired {
		t.Errorf("after timeout decision: %q", r.Decision)
	}
}

func TestDecide_TwiceFails(t *testing.T) {
	s := NewMemoryStore()
	_ = s.Create(context.Background(), Request{ID: "x"})
	_, _ = s.Decide(context.Background(), "x", DecisionAllow, "a", "")
	_, err := s.Decide(context.Background(), "x", DecisionDeny, "b", "")
	if !errors.Is(err, ErrAlreadyDecided) {
		t.Errorf("expected ErrAlreadyDecided, got %v", err)
	}
}

func TestList_FiltersByTenant(t *testing.T) {
	s := NewMemoryStore()
	_ = s.Create(context.Background(), Request{ID: "1", Tenant: "acme"})
	_ = s.Create(context.Background(), Request{ID: "2", Tenant: "globex"})
	_ = s.Create(context.Background(), Request{ID: "3", Tenant: "acme"})
	got, _ := s.List(context.Background(), Filter{Tenant: "acme"})
	if len(got) != 2 {
		t.Errorf("acme should have 2 requests, got %d", len(got))
	}
}

func TestList_OnlyOpenFiltersDecided(t *testing.T) {
	s := NewMemoryStore()
	_ = s.Create(context.Background(), Request{ID: "1"})
	_ = s.Create(context.Background(), Request{ID: "2"})
	_, _ = s.Decide(context.Background(), "1", DecisionAllow, "a", "")
	got, _ := s.List(context.Background(), Filter{OnlyOpen: true})
	if len(got) != 1 || got[0].ID != "2" {
		t.Errorf("only-open filter: %v", got)
	}
}
