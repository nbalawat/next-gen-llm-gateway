// Package registry holds the model registry: the versioned source of
// truth for which logical aliases resolve to which concrete provider
// models, in what preference order, with what capabilities and prices.
//
// The MemoryRegistry implements the Registry interface from a Go
// struct. A YAML-backed implementation will compose around it without
// changing the interface.
package registry

import (
	"errors"
	"sort"
	"sync"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// Resolution is one (provider, concrete-model) candidate for an alias.
// The router tries Resolutions in order and fails over on retryable
// errors / capability gaps.
type Resolution struct {
	Provider string  // matches adapters.Provider.Name()
	Model    string  // concrete provider-side model id
	// Region is informational and used by routing for data-residency.
	Region string
}

// ModelEntry is the full registry record for one alias.
type ModelEntry struct {
	Alias        string
	Resolutions  []Resolution
	// Caps overrides the per-provider declared capabilities. May be nil
	// to use the adapter's defaults.
	Caps map[string]ir.CapabilitySet
	// Price is keyed by "<provider>/<concrete-model>".
	Price map[string]Price
}

// Price is the per-million-token price table for a concrete model.
type Price struct {
	InputPerMTok          float64
	OutputPerMTok         float64
	CachedInputPerMTok    float64
	CachedWritePerMTok    float64
	Currency              string // ISO 4217; default "USD"
}

// ErrAliasNotFound is returned when an alias is not in the registry.
var ErrAliasNotFound = errors.New("registry: alias not found")

// Registry is the read interface used by routing.
type Registry interface {
	Resolve(alias string) (ModelEntry, error)
	List() []string
	// CapsOverride returns a per-provider capability override for an
	// alias's concrete model, if the registry has one declared.
	CapsOverride(alias, provider, model string) (ir.CapabilitySet, bool)
	// PriceFor returns the price for (provider, concrete-model) on this
	// alias's price table, if one is declared.
	PriceFor(alias, provider, model string) (Price, bool)
}

// MemoryRegistry is an in-memory Registry.
type MemoryRegistry struct {
	mu      sync.RWMutex
	entries map[string]ModelEntry
}

// NewMemoryRegistry returns an empty MemoryRegistry.
func NewMemoryRegistry() *MemoryRegistry {
	return &MemoryRegistry{entries: map[string]ModelEntry{}}
}

// Add registers an alias entry (overwriting any prior entry).
func (r *MemoryRegistry) Add(e ModelEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries[e.Alias] = e
}

// AddMany registers multiple entries.
func (r *MemoryRegistry) AddMany(es ...ModelEntry) {
	for _, e := range es {
		r.Add(e)
	}
}

func (r *MemoryRegistry) Resolve(alias string) (ModelEntry, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.entries[alias]
	if !ok {
		return ModelEntry{}, ErrAliasNotFound
	}
	return e, nil
}

func (r *MemoryRegistry) List() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.entries))
	for k := range r.entries {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (r *MemoryRegistry) CapsOverride(alias, provider, model string) (ir.CapabilitySet, bool) {
	e, err := r.Resolve(alias)
	if err != nil {
		return nil, false
	}
	if e.Caps == nil {
		return nil, false
	}
	key := provider + "/" + model
	c, ok := e.Caps[key]
	return c, ok
}

func (r *MemoryRegistry) PriceFor(alias, provider, model string) (Price, bool) {
	e, err := r.Resolve(alias)
	if err != nil {
		return Price{}, false
	}
	if e.Price == nil {
		return Price{}, false
	}
	key := provider + "/" + model
	p, ok := e.Price[key]
	return p, ok
}
