// Package cost projects, reserves, and settles per-request dollar
// budgets. Pricing is sourced from the model registry; reservations
// are placed against the quota.Limiter's UnitUSDMicros buckets.
package cost

import (
	"context"
	"fmt"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/middleware/quota"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/registry"
)

// USDPerMTok = 1 USD per million tokens; convert to micro-USD per token.
func microsFromPerMTok(perMTok float64, tokens int) int64 {
	// perMTok USD / 1e6 tokens * tokens = USD; * 1e6 to micros.
	return int64(perMTok * float64(tokens))
}

// Calculator turns a (price, usage) tuple into micro-USD.
type Calculator struct{}

// Project returns the projected upper-bound cost for a request given
// the model's price, the input token count, and the maximum output
// tokens the model could produce.
func (Calculator) Project(p registry.Price, inputTokens, maxOutputTokens int) int64 {
	return microsFromPerMTok(p.InputPerMTok, inputTokens) +
		microsFromPerMTok(p.OutputPerMTok, maxOutputTokens)
}

// Actual returns the realized cost given final usage (output is what
// the provider reported as completion tokens). Cache fields are
// honored when the registry's Price defines a cache rate.
func (Calculator) Actual(p registry.Price, u ir.Usage) int64 {
	regular := microsFromPerMTok(p.InputPerMTok, u.InputTokens-u.CacheReadInputTokens) +
		microsFromPerMTok(p.OutputPerMTok, u.OutputTokens)
	cacheRead := microsFromPerMTok(p.CachedInputPerMTok, u.CacheReadInputTokens)
	cacheWrite := microsFromPerMTok(p.CachedWritePerMTok, u.CacheCreationInputTokens)
	return regular + cacheRead + cacheWrite
}

// Accountant ties the quota limiter, the registry, and the calculator
// together. It is the entry point middleware code uses.
type Accountant struct {
	Lim   quota.Limiter
	Reg   registry.Registry
	Calc  Calculator
}

// NewAccountant builds an Accountant.
func NewAccountant(lim quota.Limiter, reg registry.Registry) *Accountant {
	return &Accountant{Lim: lim, Reg: reg, Calc: Calculator{}}
}

// Reservation wraps quota.Reservation with the price and metadata
// needed to compute actual settlement.
type Reservation struct {
	res        quota.Reservation
	price      registry.Price
	calculator Calculator
	tenantKey  quota.Key
	projected  int64
}

// Projected returns the micro-USD that was reserved at admit time.
func (r *Reservation) Projected() int64 { return r.projected }

// Settle finalizes the reservation against the provider-reported usage.
func (r *Reservation) Settle(usage ir.Usage) (int64, error) {
	actual := r.calculator.Actual(r.price, usage)
	if err := r.res.Settle(float64(actual)); err != nil {
		return actual, err
	}
	return actual, nil
}

// Reserve projects upper-bound cost, looks up the tenant's USD bucket,
// and reserves on it. Returns a Reservation handle to call Settle on at
// stream end.
//
// alias is the request's logical model alias (matches the registry).
// provider/concreteModel identify which entry's price table to use.
// tenant is the tenant id; inputTokens and maxOutputTokens drive the
// upper-bound projection.
func (a *Accountant) Reserve(
	ctx context.Context,
	alias, provider, concreteModel, tenant string,
	inputTokens, maxOutputTokens int,
) (*Reservation, error) {
	price, ok := a.Reg.PriceFor(alias, provider, concreteModel)
	if !ok {
		// No price declared: cost-accounting is a no-op for this request.
		return &Reservation{
			res: noopReservation{},
		}, nil
	}
	projected := a.Calc.Project(price, inputTokens, maxOutputTokens)
	key := quota.Key{Dim: quota.DimTenant, Unit: quota.UnitUSDMicros, Value: tenant}
	res, err := a.Lim.Reserve(ctx, key, float64(projected))
	if err != nil {
		return nil, fmt.Errorf("cost: reserve: %w", err)
	}
	return &Reservation{
		res:        res,
		price:      price,
		calculator: a.Calc,
		tenantKey:  key,
		projected:  projected,
	}, nil
}

// noopReservation is used when no price is on file. Settle is a no-op
// and never errors so callers don't need to special-case the path.
type noopReservation struct{}

func (noopReservation) Settle(_ float64) error { return nil }
