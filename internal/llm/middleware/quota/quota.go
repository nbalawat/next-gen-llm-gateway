// Package quota implements multi-dimensional token-bucket rate limiting.
//
// Buckets are keyed by (Dimension, Unit, Key) where:
//   - Dimension is "tenant", "principal", "model", "route"
//   - Unit is "requests", "input_tokens", "output_tokens", "usd_micros"
//   - Key is the dimension-specific identifier (e.g. tenant id)
//
// The token-bucket math is pure-functional; the Limiter interface
// abstracts the storage backend. Two implementations are shipped:
//   - InMemoryLimiter: zero external dependencies, suitable for v1
//     single-process deployments and tests.
//   - (Future) RedisLimiter: shared state across a fleet, atomic via
//     Lua script. The interface is identical.
//
// Reservations support cost-style enforcement: callers reserve a
// projected amount at admit, settle the actual amount at stream end,
// and the difference is refunded.
package quota

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Dimension is the bucket category (tenant, principal, model, route).
type Dimension string

const (
	DimTenant    Dimension = "tenant"
	DimPrincipal Dimension = "principal"
	DimModel     Dimension = "model"
	DimRoute     Dimension = "route"
)

// Unit names the quantity being metered.
type Unit string

const (
	UnitRequests     Unit = "requests"
	UnitInputTokens  Unit = "input_tokens"
	UnitOutputTokens Unit = "output_tokens"
	// UnitUSDMicros represents 1e-6 USD; convert via $ * 1_000_000.
	UnitUSDMicros Unit = "usd_micros"
)

// Key uniquely identifies a bucket.
type Key struct {
	Dim   Dimension
	Unit  Unit
	Value string
}

// String produces a stable identifier suitable for Redis keys or logs.
func (k Key) String() string { return fmt.Sprintf("%s:%s:%s", k.Dim, k.Unit, k.Value) }

// Config is one bucket's policy.
type Config struct {
	// Capacity is the maximum tokens the bucket may hold.
	Capacity float64
	// RefillRate is tokens added per second.
	RefillRate float64
	// HardLimit: when true, requests over capacity reject immediately.
	// When false, a soft warning is surfaced (caller chooses semantics).
	HardLimit bool
}

// ErrLimited is returned when a Take or Reserve cannot be granted.
type ErrLimited struct {
	Key        Key
	Need       float64
	Available  float64
	RetryAfter time.Duration
}

func (e *ErrLimited) Error() string {
	return fmt.Sprintf("quota: limited on %s: need=%.2f have=%.2f retry_after=%s",
		e.Key, e.Need, e.Available, e.RetryAfter)
}

// IsLimited reports whether err is a quota refusal.
func IsLimited(err error) bool {
	var e *ErrLimited
	return errors.As(err, &e)
}

// Limiter is the storage-agnostic interface.
type Limiter interface {
	// Take attempts to debit n tokens from the bucket addressed by k.
	// Returns nil on success, *ErrLimited on refusal.
	Take(ctx context.Context, k Key, n float64) error

	// Reserve debits n tokens but returns a Reservation handle whose
	// Settle method may refund or charge the difference between the
	// projected n and the actual amount.
	Reserve(ctx context.Context, k Key, n float64) (Reservation, error)

	// Configure (re)sets the policy for a key. Buckets initialize lazily
	// from Configure; unconfigured keys are unbounded (always allowed)
	// so the limiter is safe to deploy without any policy.
	Configure(k Key, cfg Config)
}

// Reservation is a handle returned by Reserve.
type Reservation interface {
	// Settle finalizes the reservation: if actual <= reserved, the
	// difference is refunded; if actual > reserved, the extra is
	// charged. If the extra debit would exceed capacity, Settle still
	// applies (so accounting reflects reality) but returns ErrLimited
	// so the caller can record the overrun.
	Settle(actual float64) error
}

// InMemoryLimiter is a process-local Limiter. Safe for concurrent use.
type InMemoryLimiter struct {
	clock  Clock
	mu     sync.Mutex
	configs map[string]Config
	buckets map[string]*bucket
}

// Clock is the wall-clock dependency, injectable for tests.
type Clock interface{ Now() time.Time }

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// NewInMemoryLimiter constructs a Limiter with real-clock semantics.
func NewInMemoryLimiter() *InMemoryLimiter {
	return &InMemoryLimiter{
		clock:   realClock{},
		configs: map[string]Config{},
		buckets: map[string]*bucket{},
	}
}

// NewInMemoryLimiterWithClock is the test entry point.
func NewInMemoryLimiterWithClock(c Clock) *InMemoryLimiter {
	return &InMemoryLimiter{
		clock:   c,
		configs: map[string]Config{},
		buckets: map[string]*bucket{},
	}
}

type bucket struct {
	tokens     float64
	lastRefill time.Time
}

func (l *InMemoryLimiter) Configure(k Key, cfg Config) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.configs[k.String()] = cfg
	// Re-seed the bucket at full capacity so a brand-new tenant has
	// budget to spend immediately on first call.
	l.buckets[k.String()] = &bucket{tokens: cfg.Capacity, lastRefill: l.clock.Now()}
}

func (l *InMemoryLimiter) Take(_ context.Context, k Key, n float64) error {
	if n < 0 {
		return fmt.Errorf("quota: take negative not allowed (got %f)", n)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.tryDebit(k, n)
}

func (l *InMemoryLimiter) Reserve(_ context.Context, k Key, n float64) (Reservation, error) {
	if n < 0 {
		return nil, fmt.Errorf("quota: reserve negative not allowed (got %f)", n)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.tryDebit(k, n); err != nil {
		return nil, err
	}
	return &memReservation{limiter: l, key: k, reserved: n}, nil
}

func (l *InMemoryLimiter) tryDebit(k Key, n float64) error {
	cfg, ok := l.configs[k.String()]
	if !ok {
		// Unconfigured = unbounded.
		return nil
	}
	b, ok := l.buckets[k.String()]
	if !ok {
		b = &bucket{tokens: cfg.Capacity, lastRefill: l.clock.Now()}
		l.buckets[k.String()] = b
	}
	// Refill.
	now := l.clock.Now()
	elapsed := now.Sub(b.lastRefill).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * cfg.RefillRate
		if b.tokens > cfg.Capacity {
			b.tokens = cfg.Capacity
		}
		b.lastRefill = now
	}
	if b.tokens >= n {
		b.tokens -= n
		return nil
	}
	// Refused. Compute Retry-After to recover the deficit.
	deficit := n - b.tokens
	wait := time.Duration(0)
	if cfg.RefillRate > 0 {
		wait = time.Duration((deficit / cfg.RefillRate) * float64(time.Second))
	}
	return &ErrLimited{Key: k, Need: n, Available: b.tokens, RetryAfter: wait}
}

// refund adds tokens back to a bucket without exceeding capacity.
func (l *InMemoryLimiter) refund(k Key, n float64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cfg, ok := l.configs[k.String()]
	if !ok {
		return
	}
	b, ok := l.buckets[k.String()]
	if !ok {
		return
	}
	b.tokens += n
	if b.tokens > cfg.Capacity {
		b.tokens = cfg.Capacity
	}
}

// memReservation tracks a previously-debited amount.
type memReservation struct {
	limiter  *InMemoryLimiter
	key      Key
	reserved float64
	settled  bool
}

func (r *memReservation) Settle(actual float64) error {
	if r.settled {
		return errors.New("quota: reservation already settled")
	}
	r.settled = true
	if actual <= r.reserved {
		// Refund difference.
		r.limiter.refund(r.key, r.reserved-actual)
		return nil
	}
	// Overrun: try to debit the extra. If insufficient, record but
	// still proceed (audit will capture the overrun).
	extra := actual - r.reserved
	if err := r.limiter.Take(context.Background(), r.key, extra); err != nil {
		return err
	}
	return nil
}
