// Package compliance implements the data-residency and crypto-mode
// hooks the gateway needs to be deployable in regulated environments
// (SOC 2 Type II, HIPAA, FedRAMP Moderate).
//
// The two enforcement primitives are:
//
//  1. RegionFilter — wraps a registry.Registry and removes resolutions
//     whose Region tag does not match an operator-supplied allowlist.
//     Used to pin a tenant to US-only providers, EU-only providers, etc.
//
//  2. FIPSMode (build tag, see fips.go) — a build flag that links the
//     binary against a FIPS-validated TLS module. The flag affects the
//     runtime startup banner so audit logs record whether a binary
//     was running in a FIPS-validated mode.
package compliance

import (
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/registry"
)

// RegionFilter wraps an underlying registry and exposes the same
// Registry interface, but with each ModelEntry's Resolutions filtered
// to those whose Region is in the allowed set.
//
// Resolutions with an empty Region pass through iff AllowUnregioned is
// true. Empty allowed set means "no filtering" (passthrough).
type RegionFilter struct {
	Inner           registry.Registry
	Allowed         []string
	AllowUnregioned bool
}

// NewRegionFilter constructs a filter. If allowed is empty the filter
// is a no-op passthrough.
func NewRegionFilter(inner registry.Registry, allowed []string, allowUnregioned bool) *RegionFilter {
	return &RegionFilter{Inner: inner, Allowed: allowed, AllowUnregioned: allowUnregioned}
}

func (f *RegionFilter) allowed(region string) bool {
	if len(f.Allowed) == 0 {
		return true
	}
	if region == "" {
		return f.AllowUnregioned
	}
	for _, a := range f.Allowed {
		if a == region {
			return true
		}
	}
	return false
}

// Resolve filters out resolutions whose region is not on the allow
// list. If no resolutions survive, the result is ErrAliasNotFound to
// be honest about the policy outcome (rather than silently returning
// an empty list that the router would then try to dispatch against).
func (f *RegionFilter) Resolve(alias string) (registry.ModelEntry, error) {
	entry, err := f.Inner.Resolve(alias)
	if err != nil {
		return registry.ModelEntry{}, err
	}
	out := entry
	out.Resolutions = nil
	for _, r := range entry.Resolutions {
		if f.allowed(r.Region) {
			out.Resolutions = append(out.Resolutions, r)
		}
	}
	if len(out.Resolutions) == 0 {
		return registry.ModelEntry{}, registry.ErrAliasNotFound
	}
	return out, nil
}

// List delegates; the filter does not hide entire aliases, only the
// resolutions within them. (If a regulated tenant should not see an
// alias at all, that's a tenant-overlay concern handled at a higher
// layer.)
func (f *RegionFilter) List() []string { return f.Inner.List() }

// CapsOverride delegates.
func (f *RegionFilter) CapsOverride(alias, provider, model string) (ir.CapabilitySet, bool) {
	return f.Inner.CapsOverride(alias, provider, model)
}

// PriceFor delegates.
func (f *RegionFilter) PriceFor(alias, provider, model string) (registry.Price, bool) {
	return f.Inner.PriceFor(alias, provider, model)
}

// Compile-time check.
var _ registry.Registry = (*RegionFilter)(nil)

// USOnly is a convenience constructor for the most common compliance
// posture: only us-east-* and us-west-* regions are allowed, and
// unregioned resolutions are denied (forcing operators to be explicit
// about every upstream).
func USOnly(inner registry.Registry) *RegionFilter {
	return NewRegionFilter(inner, []string{
		"us-east-1", "us-east-2",
		"us-west-1", "us-west-2",
		"us-central-1",
	}, false)
}
