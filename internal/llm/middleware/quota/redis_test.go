//go:build integration

package quota

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// To run: REDIS_URL=redis://localhost:6379/15 \
//         go test -tags=integration ./internal/llm/middleware/quota/...

func newClient(t *testing.T) redis.UniversalClient {
	t.Helper()
	u := os.Getenv("REDIS_URL")
	if u == "" {
		t.Skip("REDIS_URL not set; skipping Redis integration tests")
	}
	opts, err := redis.ParseURL(u)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	c := redis.NewClient(opts)
	if err := c.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("ping: %v", err)
	}
	// Use a high DB index for tests; flush to start clean.
	c.FlushDB(context.Background())
	t.Cleanup(func() {
		c.FlushDB(context.Background())
		_ = c.Close()
	})
	return c
}

func TestRedis_TakeWithinCapacity(t *testing.T) {
	l := NewRedisLimiter(newClient(t))
	k := Key{Dim: DimTenant, Unit: UnitRequests, Value: "t1"}
	l.Configure(k, Config{Capacity: 10, RefillRate: 1})
	for i := 0; i < 10; i++ {
		if err := l.Take(context.Background(), k, 1); err != nil {
			t.Fatalf("take %d: %v", i, err)
		}
	}
}

func TestRedis_RejectsOverCapacity(t *testing.T) {
	l := NewRedisLimiter(newClient(t))
	k := Key{Dim: DimTenant, Unit: UnitRequests, Value: "t1"}
	l.Configure(k, Config{Capacity: 3, RefillRate: 0.001})
	for i := 0; i < 3; i++ {
		_ = l.Take(context.Background(), k, 1)
	}
	err := l.Take(context.Background(), k, 1)
	var lim *ErrLimited
	if !errors.As(err, &lim) {
		t.Fatalf("expected ErrLimited, got %v", err)
	}
	if lim.RetryAfter <= 0 {
		t.Errorf("retry_after should be positive: %v", lim.RetryAfter)
	}
}

func TestRedis_RefillOverTime(t *testing.T) {
	l := NewRedisLimiter(newClient(t))
	k := Key{Dim: DimTenant, Unit: UnitRequests, Value: "t1"}
	l.Configure(k, Config{Capacity: 2, RefillRate: 50}) // 50 tokens/sec
	_ = l.Take(context.Background(), k, 2)
	if err := l.Take(context.Background(), k, 1); err == nil {
		t.Fatal("should be empty")
	}
	// Wait 50ms — should refill ~2.5 tokens, capped at 2.
	time.Sleep(60 * time.Millisecond)
	if err := l.Take(context.Background(), k, 2); err != nil {
		t.Errorf("after refill: %v", err)
	}
}

func TestRedis_ReserveAndSettleRefund(t *testing.T) {
	l := NewRedisLimiter(newClient(t))
	k := Key{Dim: DimTenant, Unit: UnitUSDMicros, Value: "t1"}
	l.Configure(k, Config{Capacity: 100_000, RefillRate: 0})

	r, err := l.Reserve(context.Background(), k, 50_000)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if err := r.Settle(25_000); err != nil {
		t.Fatalf("settle: %v", err)
	}
	// 75k should be available now.
	if _, err := l.Reserve(context.Background(), k, 70_000); err != nil {
		t.Errorf("post-refund reserve: %v", err)
	}
}

func TestRedis_UnconfiguredIsUnbounded(t *testing.T) {
	l := NewRedisLimiter(newClient(t))
	k := Key{Dim: DimTenant, Unit: UnitRequests, Value: "no-policy"}
	for i := 0; i < 100; i++ {
		if err := l.Take(context.Background(), k, 1); err != nil {
			t.Fatalf("unconfigured should not limit: %v", err)
		}
	}
}

func TestRedis_OverrunSettleSurfacesError(t *testing.T) {
	l := NewRedisLimiter(newClient(t))
	k := Key{Dim: DimTenant, Unit: UnitUSDMicros, Value: "t1"}
	l.Configure(k, Config{Capacity: 1000, RefillRate: 0})
	r, _ := l.Reserve(context.Background(), k, 800)
	err := r.Settle(1500) // overrun by 700; only 200 left to debit
	if err == nil {
		t.Fatal("expected error on overrun")
	}
	if !IsLimited(err) {
		t.Errorf("expected ErrLimited, got %v", err)
	}
}
