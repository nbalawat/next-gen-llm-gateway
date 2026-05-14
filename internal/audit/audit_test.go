package audit

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/tenant"
)

func TestMemorySink_AppendAssignsSeqAndChain(t *testing.T) {
	s := NewMemorySink()
	ctx := context.Background()
	a, err := s.Append(ctx, Event{OccurredAt: t0(), RequestID: "r1", Tenant: "t1", Route: "/v1/messages", Outcome: OutcomeOK})
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	if a.Seq != 1 {
		t.Errorf("first seq: %d", a.Seq)
	}
	if a.PrevHash != zeroHash {
		t.Errorf("first prev_hash should be zero, got %q", a.PrevHash)
	}
	if a.Hash == "" || a.Hash == zeroHash {
		t.Errorf("hash unset: %q", a.Hash)
	}

	b, err := s.Append(ctx, Event{OccurredAt: t0().Add(1 * time.Second), RequestID: "r2", Tenant: "t1", Route: "/v1/messages", Outcome: OutcomeOK})
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	if b.Seq != 2 {
		t.Errorf("second seq: %d", b.Seq)
	}
	if b.PrevHash != a.Hash {
		t.Errorf("chain not linked: prev=%q, want %q", b.PrevHash, a.Hash)
	}
}

func TestMemorySink_VerifyDetectsTampering(t *testing.T) {
	s := NewMemorySink()
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		_, _ = s.Append(ctx, Event{OccurredAt: t0(), RequestID: "r", Tenant: "t", Route: "/v1/messages", Outcome: OutcomeOK})
	}
	if err := s.Verify(ctx); err != nil {
		t.Fatalf("verify clean: %v", err)
	}

	// Tamper with seq=3's body.
	s.mu.Lock()
	s.events[2].InputTokens = 999999
	s.mu.Unlock()

	err := s.Verify(ctx)
	if err == nil {
		t.Fatal("expected tamper to be detected")
	}
	if !strings.Contains(err.Error(), "chain break") {
		t.Errorf("error should call out chain break: %v", err)
	}
}

func TestMemorySink_VerifyDetectsLinkBreak(t *testing.T) {
	s := NewMemorySink()
	ctx := context.Background()
	_, _ = s.Append(ctx, Event{OccurredAt: t0(), RequestID: "a", Outcome: OutcomeOK})
	_, _ = s.Append(ctx, Event{OccurredAt: t0(), RequestID: "b", Outcome: OutcomeOK})
	if err := s.Verify(ctx); err != nil {
		t.Fatalf("verify: %v", err)
	}
	s.mu.Lock()
	s.events[1].PrevHash = "f00"
	s.mu.Unlock()
	if err := s.Verify(ctx); err == nil {
		t.Fatal("expected link break to be detected")
	}
}

func TestMemorySink_Read(t *testing.T) {
	s := NewMemorySink()
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		_, _ = s.Append(ctx, Event{OccurredAt: t0(), RequestID: "x", Outcome: OutcomeOK})
	}
	all, _ := s.Read(ctx, 0, 0)
	if len(all) != 4 {
		t.Errorf("all len: %d", len(all))
	}
	page, _ := s.Read(ctx, 1, 2)
	if len(page) != 2 {
		t.Fatalf("page len: %d", len(page))
	}
	if page[0].Seq != 2 || page[1].Seq != 3 {
		t.Errorf("page seqs: %d, %d", page[0].Seq, page[1].Seq)
	}
}

func TestRecorder_RequestStart_PullsActorFromContext(t *testing.T) {
	ctx := tenant.WithActor(context.Background(), tenant.Actor{
		Tenant:   "acme",
		Workload: tenant.Workload{ID: "svc"},
		User:     tenant.User{ID: "u-1"},
		Agent:    tenant.Agent{ID: "agent-1"},
	})
	r := NewRecorder(NewMemorySink())
	ev := r.RequestStart(ctx, "req-1", "/v1/messages")
	if ev.Tenant != "acme" || ev.ActorWorkload != "svc" || ev.ActorUser != "u-1" || ev.ActorAgent != "agent-1" {
		t.Errorf("actor not propagated: %+v", ev)
	}
}

func TestPopulateRequest_CapsAreSorted(t *testing.T) {
	ev := Event{}
	PopulateRequest(&ev, &ir.Request{
		Model:        "tier-1",
		Capabilities: ir.NewCapabilitySet(ir.CapVision, ir.CapStreaming, ir.CapTools),
	})
	want := []string{"streaming", "tools", "vision"}
	if len(ev.Capabilities) != len(want) {
		t.Fatalf("caps: %v", ev.Capabilities)
	}
	for i, c := range ev.Capabilities {
		if c != want[i] {
			t.Errorf("cap[%d]: %q want %q", i, c, want[i])
		}
	}
}

func TestPopulateResponse_Usage(t *testing.T) {
	ev := Event{}
	PopulateResponse(&ev, "anthropic-direct", "claude-opus-4-7", &ir.Response{
		Usage: &ir.Usage{InputTokens: 7, OutputTokens: 11},
	})
	if ev.ResolvedProvider != "anthropic-direct" || ev.ResolvedModel != "claude-opus-4-7" {
		t.Errorf("provider/model: %+v", ev)
	}
	if ev.InputTokens != 7 || ev.OutputTokens != 11 {
		t.Errorf("tokens: %+v", ev)
	}
}

func TestBodyDigest_IsStable(t *testing.T) {
	a, _ := BodyDigest(map[string]any{"a": 1, "b": "hi"})
	b, _ := BodyDigest(map[string]any{"a": 1, "b": "hi"})
	if a != b {
		t.Errorf("digest not stable across calls: %q vs %q", a, b)
	}
	if len(a) != 64 {
		t.Errorf("digest length: %d (want 64 hex chars)", len(a))
	}
}

func t0() time.Time {
	return time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC)
}
