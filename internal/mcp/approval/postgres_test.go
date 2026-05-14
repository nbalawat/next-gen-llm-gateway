//go:build integration

package approval

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"
)

func dsn(t *testing.T) string {
	t.Helper()
	v := os.Getenv("POSTGRES_URL")
	if v == "" {
		t.Skip("POSTGRES_URL not set; skipping Postgres integration tests")
	}
	return v
}

func newPGStore(t *testing.T) *PostgresStore {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := NewPostgresStore(ctx, PostgresConfig{DSN: dsn(t)})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := s.EnsureSchema(ctx); err != nil {
		t.Fatalf("schema: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM mcp_approvals`); err != nil {
		t.Fatalf("reset: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestPG_CreateAndGet(t *testing.T) {
	s := newPGStore(t)
	r := Request{
		ID:        "req-1",
		Tenant:    "acme",
		ServerID:  "pg",
		Tool:      "write_row",
		Args:      map[string]any{"id": 1},
		CreatedAt: time.Now().UTC(),
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}
	if err := s.Create(context.Background(), r); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := s.Get(context.Background(), "req-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Decision != DecisionPending {
		t.Errorf("decision: %q", got.Decision)
	}
	if got.Args["id"].(float64) != 1 {
		t.Errorf("args lost: %v", got.Args)
	}
}

func TestPG_DecideWakesWaiter(t *testing.T) {
	s := newPGStore(t)
	_ = s.Create(context.Background(), Request{ID: "x", ServerID: "pg", Tool: "write_row", CreatedAt: time.Now().UTC()})

	var wg sync.WaitGroup
	var got Request
	var waitErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		got, waitErr = s.Wait(context.Background(), "x")
	}()
	time.Sleep(100 * time.Millisecond) // let waiter register
	if _, err := s.Decide(context.Background(), "x", DecisionAllow, "operator", "ok"); err != nil {
		t.Fatalf("decide: %v", err)
	}
	wg.Wait()
	if waitErr != nil {
		t.Fatalf("wait: %v", waitErr)
	}
	if got.Decision != DecisionAllow || got.DecisionBy != "operator" {
		t.Errorf("decision: %+v", got)
	}
}

func TestPG_DenyShortCircuits(t *testing.T) {
	s := newPGStore(t)
	_ = s.Create(context.Background(), Request{ID: "y", ServerID: "pg", Tool: "drop_table", CreatedAt: time.Now().UTC()})

	go func() {
		time.Sleep(50 * time.Millisecond)
		_, _ = s.Decide(context.Background(), "y", DecisionDeny, "ciso", "policy violation")
	}()
	r, err := s.Wait(context.Background(), "y")
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if r.Decision != DecisionDeny {
		t.Errorf("decision: %q", r.Decision)
	}
}

func TestPG_WaitContextTimeoutMarksExpired(t *testing.T) {
	s := newPGStore(t)
	_ = s.Create(context.Background(), Request{ID: "z", ServerID: "pg", Tool: "t", CreatedAt: time.Now().UTC()})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := s.Wait(ctx, "z"); err == nil {
		t.Fatal("expected ctx error")
	}
	r, err := s.Get(context.Background(), "z")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if r.Decision != DecisionExpired {
		t.Errorf("expected expired, got %q", r.Decision)
	}
}

func TestPG_ListFiltersByTenant(t *testing.T) {
	s := newPGStore(t)
	_ = s.Create(context.Background(), Request{ID: "a", Tenant: "acme", ServerID: "x", Tool: "t", CreatedAt: time.Now().UTC()})
	_ = s.Create(context.Background(), Request{ID: "b", Tenant: "globex", ServerID: "x", Tool: "t", CreatedAt: time.Now().UTC()})
	_ = s.Create(context.Background(), Request{ID: "c", Tenant: "acme", ServerID: "x", Tool: "t", CreatedAt: time.Now().UTC()})

	got, _ := s.List(context.Background(), Filter{Tenant: "acme"})
	if len(got) != 2 {
		t.Errorf("acme count: %d", len(got))
	}
}
