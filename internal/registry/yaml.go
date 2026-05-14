// Package registry — YAML loader.
//
// The YAML schema mirrors ModelEntry: a top-level `aliases` map keyed
// by alias name. Each alias declares an ordered preference list of
// resolutions (provider + concrete model + optional region), an
// optional per-provider capability override map, and an optional per-
// provider price table. Tenants may layer overlays via separate files
// merged at load time.
//
// Example:
//
//	aliases:
//	  tier-1-reasoning:
//	    resolutions:
//	      - provider: anthropic-direct
//	        model: claude-opus-4-7
//	      - provider: openai-direct
//	        model: o3
//	    caps:
//	      anthropic-direct/claude-opus-4-7: [streaming, tools, vision, thinking, prompt_cache_breakpoints]
//	      openai-direct/o3: [streaming, tools, thinking]
//	    prices:
//	      anthropic-direct/claude-opus-4-7:
//	        input_per_mtok: 15.00
//	        output_per_mtok: 75.00
//	        cached_input_per_mtok: 1.50
//	        cached_write_per_mtok: 18.75
//	        currency: USD
package registry

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	"gopkg.in/yaml.v3"
)

// yamlDocument is the on-disk shape.
type yamlDocument struct {
	Aliases map[string]yamlAlias `yaml:"aliases"`
}

type yamlAlias struct {
	Resolutions []yamlResolution           `yaml:"resolutions"`
	Caps        map[string][]string        `yaml:"caps,omitempty"`
	Prices      map[string]yamlPrice       `yaml:"prices,omitempty"`
}

type yamlResolution struct {
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
	Region   string `yaml:"region,omitempty"`
}

type yamlPrice struct {
	InputPerMTok       float64 `yaml:"input_per_mtok"`
	OutputPerMTok      float64 `yaml:"output_per_mtok"`
	CachedInputPerMTok float64 `yaml:"cached_input_per_mtok,omitempty"`
	CachedWritePerMTok float64 `yaml:"cached_write_per_mtok,omitempty"`
	Currency           string  `yaml:"currency,omitempty"`
}

// LoadYAML reads YAML from r and returns a populated MemoryRegistry.
func LoadYAML(r io.Reader) (*MemoryRegistry, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("registry: read: %w", err)
	}
	var doc yamlDocument
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("registry: yaml unmarshal: %w", err)
	}
	reg := NewMemoryRegistry()
	for alias, entry := range doc.Aliases {
		if alias == "" {
			return nil, fmt.Errorf("registry: empty alias key")
		}
		if len(entry.Resolutions) == 0 {
			return nil, fmt.Errorf("registry: alias %q has no resolutions", alias)
		}
		resolutions := make([]Resolution, len(entry.Resolutions))
		for i, r := range entry.Resolutions {
			if r.Provider == "" || r.Model == "" {
				return nil, fmt.Errorf("registry: alias %q resolution %d: provider and model are required", alias, i)
			}
			resolutions[i] = Resolution{Provider: r.Provider, Model: r.Model, Region: r.Region}
		}
		var caps map[string]ir.CapabilitySet
		if len(entry.Caps) > 0 {
			caps = make(map[string]ir.CapabilitySet, len(entry.Caps))
			for key, names := range entry.Caps {
				if !strings.Contains(key, "/") {
					return nil, fmt.Errorf("registry: alias %q caps key %q must be \"<provider>/<model>\"", alias, key)
				}
				set := ir.NewCapabilitySet()
				for _, n := range names {
					set.Add(ir.Capability(n))
				}
				caps[key] = set
			}
		}
		var prices map[string]Price
		if len(entry.Prices) > 0 {
			prices = make(map[string]Price, len(entry.Prices))
			for key, p := range entry.Prices {
				if !strings.Contains(key, "/") {
					return nil, fmt.Errorf("registry: alias %q prices key %q must be \"<provider>/<model>\"", alias, key)
				}
				cur := p.Currency
				if cur == "" {
					cur = "USD"
				}
				prices[key] = Price{
					InputPerMTok:       p.InputPerMTok,
					OutputPerMTok:      p.OutputPerMTok,
					CachedInputPerMTok: p.CachedInputPerMTok,
					CachedWritePerMTok: p.CachedWritePerMTok,
					Currency:           cur,
				}
			}
		}
		reg.Add(ModelEntry{
			Alias:       alias,
			Resolutions: resolutions,
			Caps:        caps,
			Price:       prices,
		})
	}
	return reg, nil
}

// LoadYAMLFile is a convenience wrapper that opens path and calls LoadYAML.
func LoadYAMLFile(path string) (*MemoryRegistry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("registry: open %q: %w", path, err)
	}
	defer f.Close()
	return LoadYAML(f)
}

// MergeOverlay applies an overlay registry on top of base. For each
// alias in overlay, the alias replaces the base alias entirely. This
// is the semantic per-tenant config wants: a tenant either accepts
// the platform-level alias as-is or overrides it wholesale.
func MergeOverlay(base, overlay *MemoryRegistry) *MemoryRegistry {
	out := NewMemoryRegistry()
	for _, alias := range base.List() {
		entry, _ := base.Resolve(alias)
		out.Add(entry)
	}
	for _, alias := range overlay.List() {
		entry, _ := overlay.Resolve(alias)
		out.Add(entry)
	}
	return out
}
