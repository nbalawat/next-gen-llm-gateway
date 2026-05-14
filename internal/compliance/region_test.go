package compliance

import (
	"errors"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/registry"
)

func newBase() *registry.MemoryRegistry {
	r := registry.NewMemoryRegistry()
	r.Add(registry.ModelEntry{
		Alias: "tier-1",
		Resolutions: []registry.Resolution{
			{Provider: "anthropic-direct", Model: "claude-opus-4-7", Region: "us-east-1"},
			{Provider: "openai-direct", Model: "o3", Region: "us-west-2"},
			{Provider: "gemini-aistudio", Model: "gemini-2.5-pro", Region: "eu-west-1"},
		},
	})
	r.Add(registry.ModelEntry{
		Alias: "local-only",
		Resolutions: []registry.Resolution{
			{Provider: "ollama", Model: "llama3.1"}, // no Region tag
		},
	})
	return r
}

func TestUSOnly_FiltersOutEU(t *testing.T) {
	f := USOnly(newBase())
	entry, err := f.Resolve("tier-1")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(entry.Resolutions) != 2 {
		t.Fatalf("expected 2 US resolutions, got %d", len(entry.Resolutions))
	}
	for _, r := range entry.Resolutions {
		if r.Region == "eu-west-1" {
			t.Errorf("EU resolution leaked: %+v", r)
		}
	}
}

func TestUSOnly_RejectsUnregionedByDefault(t *testing.T) {
	f := USOnly(newBase())
	_, err := f.Resolve("local-only")
	if !errors.Is(err, registry.ErrAliasNotFound) {
		t.Errorf("unregioned should be filtered out, got %v", err)
	}
}

func TestRegionFilter_AllowUnregioned(t *testing.T) {
	f := NewRegionFilter(newBase(), []string{"us-east-1"}, true)
	entry, err := f.Resolve("local-only")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(entry.Resolutions) != 1 {
		t.Errorf("unregioned should pass: %v", entry.Resolutions)
	}
}

func TestEmptyAllowedIsNoOp(t *testing.T) {
	f := NewRegionFilter(newBase(), nil, false)
	entry, err := f.Resolve("tier-1")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(entry.Resolutions) != 3 {
		t.Errorf("empty allowed should be passthrough, got %d", len(entry.Resolutions))
	}
}

func TestFilteredAllResolutionsGoneReturnsNotFound(t *testing.T) {
	f := NewRegionFilter(newBase(), []string{"ap-south-1"}, false)
	_, err := f.Resolve("tier-1")
	if !errors.Is(err, registry.ErrAliasNotFound) {
		t.Errorf("expected ErrAliasNotFound when no resolutions survive, got %v", err)
	}
}

func TestDelegatesListAndCaps(t *testing.T) {
	f := USOnly(newBase())
	if got := f.List(); len(got) != 2 {
		t.Errorf("list: %v", got)
	}
	if _, ok := f.CapsOverride("tier-1", "anthropic-direct", "claude-opus-4-7"); ok {
		t.Errorf("no caps configured but lookup returned ok")
	}
}
