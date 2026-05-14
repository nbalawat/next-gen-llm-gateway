package cost

import (
	"context"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/middleware/quota"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/registry"
)

func priceFixture() registry.Price {
	return registry.Price{
		InputPerMTok:       3.00,
		OutputPerMTok:      15.00,
		CachedInputPerMTok: 0.30,
		CachedWritePerMTok: 3.75,
		Currency:           "USD",
	}
}

func TestProject_UpperBound(t *testing.T) {
	c := Calculator{}
	// 1000 input * 3.00/MTok = 0.003 USD = 3000 micros
	// 500 output * 15.00/MTok = 0.0075 USD = 7500 micros
	// Total = 10500 micros
	got := c.Project(priceFixture(), 1000, 500)
	if got != 10500 {
		t.Errorf("project: %d", got)
	}
}

func TestActual_WithCacheBreakdown(t *testing.T) {
	c := Calculator{}
	// 1000 input, of which 800 came from cache read.
	// Regular input: (1000 - 800) * 3.00 = 600 micros
	// Cache read:    800 * 0.30          = 240 micros
	// Cache write:   100 * 3.75          = 375 micros
	// Output 500 * 15.00 = 7500 micros
	// Total = 600 + 240 + 375 + 7500 = 8715
	got := c.Actual(priceFixture(), ir.Usage{
		InputTokens:              1000,
		OutputTokens:             500,
		CacheReadInputTokens:     800,
		CacheCreationInputTokens: 100,
	})
	if got != 8715 {
		t.Errorf("actual: %d", got)
	}
}

func TestAccountant_ReserveAndSettleRefund(t *testing.T) {
	reg := registry.NewMemoryRegistry()
	reg.Add(registry.ModelEntry{
		Alias:       "tier-1",
		Resolutions: []registry.Resolution{{Provider: "p", Model: "m"}},
		Price:       map[string]registry.Price{"p/m": priceFixture()},
	})
	lim := quota.NewInMemoryLimiter()
	lim.Configure(quota.Key{Dim: quota.DimTenant, Unit: quota.UnitUSDMicros, Value: "acme"},
		quota.Config{Capacity: 1_000_000, RefillRate: 0})

	a := NewAccountant(lim, reg)
	// Project: 1000 input * 3 + 500 output * 15 = 3000 + 7500 = 10500 micros
	r, err := a.Reserve(context.Background(), "tier-1", "p", "m", "acme", 1000, 500)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if r.Projected() != 10500 {
		t.Errorf("projected: %d", r.Projected())
	}
	// Actual: only 100 output. Difference should be refunded.
	actual, err := r.Settle(ir.Usage{InputTokens: 1000, OutputTokens: 100})
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	// Actual = 1000*3 + 100*15 = 3000 + 1500 = 4500
	if actual != 4500 {
		t.Errorf("actual settled: %d", actual)
	}

	// Refunded budget = 10500 - 4500 = 6000. Reserve that exactly again.
	if _, err := a.Reserve(context.Background(), "tier-1", "p", "m", "acme", 0, 400); err != nil {
		t.Errorf("post-refund reserve should succeed: %v", err)
	}
}

func TestAccountant_NoPriceIsNoop(t *testing.T) {
	reg := registry.NewMemoryRegistry()
	reg.Add(registry.ModelEntry{
		Alias:       "no-price",
		Resolutions: []registry.Resolution{{Provider: "p", Model: "m"}},
	})
	lim := quota.NewInMemoryLimiter()
	a := NewAccountant(lim, reg)
	r, err := a.Reserve(context.Background(), "no-price", "p", "m", "acme", 100, 100)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if r.Projected() != 0 {
		t.Errorf("projected should be zero when no price: %d", r.Projected())
	}
	if _, err := r.Settle(ir.Usage{InputTokens: 100, OutputTokens: 100}); err != nil {
		t.Errorf("settle: %v", err)
	}
}

func TestAccountant_OverBudgetRejects(t *testing.T) {
	reg := registry.NewMemoryRegistry()
	reg.Add(registry.ModelEntry{
		Alias:       "x",
		Resolutions: []registry.Resolution{{Provider: "p", Model: "m"}},
		Price:       map[string]registry.Price{"p/m": priceFixture()},
	})
	lim := quota.NewInMemoryLimiter()
	lim.Configure(quota.Key{Dim: quota.DimTenant, Unit: quota.UnitUSDMicros, Value: "small"},
		quota.Config{Capacity: 1_000, RefillRate: 0}) // $0.001 budget
	a := NewAccountant(lim, reg)

	// 1000 input + 1000 output = 3000 + 15000 = 18000 micros, over 1000.
	_, err := a.Reserve(context.Background(), "x", "p", "m", "small", 1000, 1000)
	if err == nil {
		t.Fatal("expected reservation to fail on tiny budget")
	}
	if !quota.IsLimited(err) {
		t.Errorf("expected quota.ErrLimited, got %T", err)
	}
}
