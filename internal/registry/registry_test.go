package registry

import (
	"errors"
	"reflect"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

func TestMemoryRegistry_ResolveOrderPreserved(t *testing.T) {
	r := NewMemoryRegistry()
	r.Add(ModelEntry{
		Alias: "tier-1",
		Resolutions: []Resolution{
			{Provider: "anthropic-direct", Model: "claude-opus-4-7"},
			{Provider: "openai-direct", Model: "o3"},
			{Provider: "gemini-aistudio", Model: "gemini-2.5-pro"},
		},
	})
	e, err := r.Resolve("tier-1")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	want := []Resolution{
		{Provider: "anthropic-direct", Model: "claude-opus-4-7"},
		{Provider: "openai-direct", Model: "o3"},
		{Provider: "gemini-aistudio", Model: "gemini-2.5-pro"},
	}
	if !reflect.DeepEqual(e.Resolutions, want) {
		t.Errorf("got %+v, want %+v", e.Resolutions, want)
	}
}

func TestMemoryRegistry_ResolveMissingReturnsSentinel(t *testing.T) {
	r := NewMemoryRegistry()
	if _, err := r.Resolve("nope"); !errors.Is(err, ErrAliasNotFound) {
		t.Fatalf("expected ErrAliasNotFound, got %v", err)
	}
}

func TestMemoryRegistry_CapsOverride(t *testing.T) {
	r := NewMemoryRegistry()
	caps := ir.NewCapabilitySet(ir.CapStreaming)
	r.Add(ModelEntry{
		Alias:       "constrained",
		Resolutions: []Resolution{{Provider: "ollama", Model: "llama3.1"}},
		Caps:        map[string]ir.CapabilitySet{"ollama/llama3.1": caps},
	})
	got, ok := r.CapsOverride("constrained", "ollama", "llama3.1")
	if !ok {
		t.Fatal("override not found")
	}
	if !got.Has(ir.CapStreaming) {
		t.Errorf("got %v", got)
	}
	if _, ok := r.CapsOverride("constrained", "openai-direct", "gpt-4o"); ok {
		t.Error("unrelated provider should not match")
	}
}

func TestMemoryRegistry_PriceLookup(t *testing.T) {
	r := NewMemoryRegistry()
	r.Add(ModelEntry{
		Alias:       "x",
		Resolutions: []Resolution{{Provider: "openai-direct", Model: "gpt-4o"}},
		Price: map[string]Price{
			"openai-direct/gpt-4o": {InputPerMTok: 2.5, OutputPerMTok: 10.0, Currency: "USD"},
		},
	})
	p, ok := r.PriceFor("x", "openai-direct", "gpt-4o")
	if !ok {
		t.Fatal("price not found")
	}
	if p.InputPerMTok != 2.5 || p.OutputPerMTok != 10.0 {
		t.Errorf("price: %+v", p)
	}
}

func TestMemoryRegistry_ListSorted(t *testing.T) {
	r := NewMemoryRegistry()
	r.Add(ModelEntry{Alias: "z"})
	r.Add(ModelEntry{Alias: "a"})
	r.Add(ModelEntry{Alias: "m"})
	got := r.List()
	want := []string{"a", "m", "z"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
