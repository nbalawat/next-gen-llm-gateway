//go:build integration

package audit

import (
	"context"
	"os"
	"testing"
	"time"
)

// To run: POSTGRES_URL=postgres://gateway:gateway@localhost:5432/gateway?sslmode=disable \
//         go test -tags=integration ./internal/audit/...

func dsn(t *testing.T) string {
	t.Helper()
	v := os.Getenv("POSTGRES_URL")
	if v == "" {
		t.Skip("POSTGRES_URL not set; skipping Postgres integration tests")
	}
	return v
}

func newPGSink(t *testing.T) *PostgresSink {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := NewPostgresSink(ctx, PostgresConfig{DSN: dsn(t)})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := s.EnsureSchema(ctx); err != nil {
		t.Fatalf("schema: %v", err)
	}
	// Reset table to a known state for this test run.
	if _, err := s.pool.Exec(ctx, `DELETE FROM audit_log WHERE seq > 0`); err != nil {
		t.Fatalf("reset: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestPG_AppendAndChain(t *testing.T) {
	s := newPGSink(t)
	ctx := context.Background()

	a, err := s.Append(ctx, Event{OccurredAt: time.Now().UTC(), RequestID: "r1", Tenant: "t1", Route: "/v1/messages", Outcome: OutcomeOK})
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	if a.Seq != 1 {
		t.Errorf("first seq: %d", a.Seq)
	}
	if a.PrevHash != zeroHash {
		t.Errorf("first prev_hash should be zero, got %q", a.PrevHash)
	}

	b, err := s.Append(ctx, Event{OccurredAt: time.Now().UTC(), RequestID: "r2", Tenant: "t1", Route: "/v1/messages", Outcome: OutcomeOK})
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	if b.Seq != 2 {
		t.Errorf("second seq: %d", b.Seq)
	}
	if b.PrevHash != a.Hash {
		t.Errorf("chain not linked: %q != %q", b.PrevHash, a.Hash)
	}
}

func TestPG_ReadAndVerify(t *testing.T) {
	s := newPGSink(t)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		_, _ = s.Append(ctx, Event{
			OccurredAt:   time.Now().UTC(),
			RequestID:    "r",
			Tenant:       "t",
			Route:        "/v1/messages",
			Outcome:      OutcomeOK,
			Capabilities: []string{"streaming"},
			InputTokens:  10,
		})
	}
	events, err := s.Read(ctx, 0, 0)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(events) != 5 {
		t.Fatalf("expected 5 events, got %d", len(events))
	}
	for i, ev := range events {
		if ev.Seq != uint64(i+1) {
			t.Errorf("event %d: seq=%d", i, ev.Seq)
		}
		if len(ev.Capabilities) != 1 || ev.Capabilities[0] != "streaming" {
			t.Errorf("capabilities lost: %v", ev.Capabilities)
		}
	}
	if err := s.Verify(ctx); err != nil {
		t.Errorf("verify clean chain: %v", err)
	}
}

func TestPG_VerifyDetectsTampering(t *testing.T) {
	s := newPGSink(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		_, _ = s.Append(ctx, Event{OccurredAt: time.Now().UTC(), Tenant: "t", Outcome: OutcomeOK})
	}
	// Mutate row 2's hash to break the chain.
	if _, err := s.pool.Exec(ctx, `UPDATE audit_log SET hash = 'tampered' WHERE seq = 2`); err != nil {
		t.Fatalf("tamper: %v", err)
	}
	if err := s.Verify(ctx); err == nil {
		t.Fatal("expected chain-break detection")
	}
}

func TestPG_Len(t *testing.T) {
	s := newPGSink(t)
	ctx := context.Background()
	for i := 0; i < 7; i++ {
		_, _ = s.Append(ctx, Event{OccurredAt: time.Now().UTC(), Tenant: "t", Outcome: OutcomeOK})
	}
	n, err := s.Len(ctx)
	if err != nil {
		t.Fatalf("len: %v", err)
	}
	if n != 7 {
		t.Errorf("len: %d", n)
	}
}
