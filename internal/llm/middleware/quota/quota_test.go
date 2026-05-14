package quota

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fixedClock advances only when AdvanceBy is called.
type fixedClock struct{ now time.Time }

func (c *fixedClock) Now() time.Time { return c.now }
func (c *fixedClock) Advance(d time.Duration) {
	c.now = c.now.Add(d)
}

func newClock() *fixedClock { return &fixedClock{now: time.Unix(1_700_000_000, 0)} }

func TestTake_WithinCapacity(t *testing.T) {
	c := newClock()
	l := NewInMemoryLimiterWithClock(c)
	k := Key{Dim: DimTenant, Unit: UnitRequests, Value: "t1"}
	l.Configure(k, Config{Capacity: 10, RefillRate: 1})

	for i := 0; i < 10; i++ {
		if err := l.Take(context.Background(), k, 1); err != nil {
			t.Fatalf("take %d: %v", i, err)
		}
	}
}

func TestTake_RejectsOverCapacity(t *testing.T) {
	c := newClock()
	l := NewInMemoryLimiterWithClock(c)
	k := Key{Dim: DimTenant, Unit: UnitRequests, Value: "t1"}
	l.Configure(k, Config{Capacity: 5, RefillRate: 0.5})

	for i := 0; i < 5; i++ {
		if err := l.Take(context.Background(), k, 1); err != nil {
			t.Fatalf("take %d: %v", i, err)
		}
	}
	err := l.Take(context.Background(), k, 1)
	if !IsLimited(err) {
		t.Fatalf("expected limited, got %v", err)
	}
	var lim *ErrLimited
	if !errors.As(err, &lim) {
		t.Fatalf("type: %T", err)
	}
	if lim.RetryAfter < time.Second {
		t.Errorf("retry_after too small: %v", lim.RetryAfter)
	}
}

func TestRefill_OverTime(t *testing.T) {
	c := newClock()
	l := NewInMemoryLimiterWithClock(c)
	k := Key{Dim: DimTenant, Unit: UnitRequests, Value: "t1"}
	l.Configure(k, Config{Capacity: 5, RefillRate: 1})
	for i := 0; i < 5; i++ {
		_ = l.Take(context.Background(), k, 1)
	}
	// Empty bucket, advance 3s; expect 3 tokens of capacity recovered.
	c.Advance(3 * time.Second)
	for i := 0; i < 3; i++ {
		if err := l.Take(context.Background(), k, 1); err != nil {
			t.Fatalf("after refill take %d: %v", i, err)
		}
	}
	if err := l.Take(context.Background(), k, 1); !IsLimited(err) {
		t.Fatalf("expected limited after refilled budget exhausted; got %v", err)
	}
}

func TestRefill_CapsAtCapacity(t *testing.T) {
	c := newClock()
	l := NewInMemoryLimiterWithClock(c)
	k := Key{Dim: DimTenant, Unit: UnitRequests, Value: "t1"}
	l.Configure(k, Config{Capacity: 5, RefillRate: 100})
	// Take all 5.
	for i := 0; i < 5; i++ {
		_ = l.Take(context.Background(), k, 1)
	}
	// Wait long enough to refill far more than capacity.
	c.Advance(10 * time.Second)
	// We should be able to take 5, no more (capacity-bound).
	for i := 0; i < 5; i++ {
		if err := l.Take(context.Background(), k, 1); err != nil {
			t.Fatalf("after long wait %d: %v", i, err)
		}
	}
	if err := l.Take(context.Background(), k, 1); !IsLimited(err) {
		t.Fatal("capacity cap not enforced")
	}
}

func TestUnconfiguredKey_IsUnbounded(t *testing.T) {
	c := newClock()
	l := NewInMemoryLimiterWithClock(c)
	k := Key{Dim: DimTenant, Unit: UnitRequests, Value: "no-policy"}
	for i := 0; i < 1000; i++ {
		if err := l.Take(context.Background(), k, 1); err != nil {
			t.Fatalf("unconfigured key should not be limited: %v", err)
		}
	}
}

func TestReserve_RefundOnUnderspend(t *testing.T) {
	c := newClock()
	l := NewInMemoryLimiterWithClock(c)
	k := Key{Dim: DimTenant, Unit: UnitUSDMicros, Value: "t1"}
	l.Configure(k, Config{Capacity: 100_000, RefillRate: 0})

	r, err := l.Reserve(context.Background(), k, 50_000)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	// Settle for half of the projection — should refund the rest.
	if err := r.Settle(25_000); err != nil {
		t.Fatalf("settle: %v", err)
	}
	// Now another reservation for 70_000 should succeed because we
	// refunded 25_000 of the original 50_000.
	if _, err := l.Reserve(context.Background(), k, 70_000); err != nil {
		t.Fatalf("post-refund reserve: %v", err)
	}
}

func TestReserve_RejectsOverInitial(t *testing.T) {
	c := newClock()
	l := NewInMemoryLimiterWithClock(c)
	k := Key{Dim: DimTenant, Unit: UnitUSDMicros, Value: "t1"}
	l.Configure(k, Config{Capacity: 10_000, RefillRate: 0})
	_, err := l.Reserve(context.Background(), k, 20_000)
	if !IsLimited(err) {
		t.Fatalf("expected limited reserve, got %v", err)
	}
}

func TestReservation_OverrunSettleSurfacesError(t *testing.T) {
	c := newClock()
	l := NewInMemoryLimiterWithClock(c)
	k := Key{Dim: DimTenant, Unit: UnitUSDMicros, Value: "t1"}
	l.Configure(k, Config{Capacity: 1_000, RefillRate: 0})
	r, _ := l.Reserve(context.Background(), k, 800)
	// Actual cost was higher than reserved; remaining budget = 200, but
	// overrun is 400. Settle should attempt extra debit and return
	// ErrLimited for the unrecoverable portion.
	err := r.Settle(1_200)
	if !IsLimited(err) {
		t.Fatalf("expected ErrLimited on overrun, got %v", err)
	}
}

func TestKeys_AreIsolatedByDimension(t *testing.T) {
	c := newClock()
	l := NewInMemoryLimiterWithClock(c)
	tenant := Key{Dim: DimTenant, Unit: UnitRequests, Value: "t1"}
	user := Key{Dim: DimPrincipal, Unit: UnitRequests, Value: "u1"}
	l.Configure(tenant, Config{Capacity: 2, RefillRate: 0})
	l.Configure(user, Config{Capacity: 5, RefillRate: 0})

	// Burn the tenant bucket.
	_ = l.Take(context.Background(), tenant, 2)
	if err := l.Take(context.Background(), tenant, 1); !IsLimited(err) {
		t.Fatal("tenant should be exhausted")
	}
	// User bucket is independent.
	if err := l.Take(context.Background(), user, 1); err != nil {
		t.Fatalf("user bucket should still have budget: %v", err)
	}
}

func TestTake_NegativeRejected(t *testing.T) {
	c := newClock()
	l := NewInMemoryLimiterWithClock(c)
	k := Key{Dim: DimTenant, Unit: UnitRequests, Value: "t1"}
	l.Configure(k, Config{Capacity: 5, RefillRate: 1})
	if err := l.Take(context.Background(), k, -1); err == nil {
		t.Fatal("negative take should error")
	}
}
