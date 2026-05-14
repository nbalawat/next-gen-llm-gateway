package registry

import (
	"strings"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

func TestLoadYAML_FullExample(t *testing.T) {
	doc := `
aliases:
  tier-1-reasoning:
    resolutions:
      - provider: anthropic-direct
        model: claude-opus-4-7
        region: us-west-2
      - provider: openai-direct
        model: o3
    caps:
      anthropic-direct/claude-opus-4-7: [streaming, tools, vision, thinking, prompt_cache_breakpoints]
      openai-direct/o3: [streaming, tools, thinking]
    prices:
      anthropic-direct/claude-opus-4-7:
        input_per_mtok: 15.0
        output_per_mtok: 75.0
        cached_input_per_mtok: 1.5
        cached_write_per_mtok: 18.75
      openai-direct/o3:
        input_per_mtok: 60.0
        output_per_mtok: 240.0
        currency: USD
  fast-chat:
    resolutions:
      - provider: anthropic-direct
        model: claude-haiku-4-5
`
	reg, err := LoadYAML(strings.NewReader(doc))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	aliases := reg.List()
	if len(aliases) != 2 {
		t.Fatalf("alias count: %v", aliases)
	}
	entry, err := reg.Resolve("tier-1-reasoning")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(entry.Resolutions) != 2 {
		t.Fatalf("resolutions: %v", entry.Resolutions)
	}
	if entry.Resolutions[0].Region != "us-west-2" {
		t.Errorf("region not preserved: %+v", entry.Resolutions[0])
	}
	caps, ok := reg.CapsOverride("tier-1-reasoning", "anthropic-direct", "claude-opus-4-7")
	if !ok {
		t.Fatal("caps override not found")
	}
	for _, c := range []ir.Capability{ir.CapStreaming, ir.CapTools, ir.CapVision, ir.CapThinking, ir.CapPromptCacheBreakpoints} {
		if !caps.Has(c) {
			t.Errorf("opus should have %q", c)
		}
	}
	price, ok := reg.PriceFor("tier-1-reasoning", "openai-direct", "o3")
	if !ok {
		t.Fatal("price not found")
	}
	if price.InputPerMTok != 60.0 || price.OutputPerMTok != 240.0 {
		t.Errorf("price: %+v", price)
	}
	if price.Currency != "USD" {
		t.Errorf("currency default: %q", price.Currency)
	}
}

func TestLoadYAML_RejectsMissingFields(t *testing.T) {
	cases := []struct {
		name string
		doc  string
		want string
	}{
		{"no resolutions", `aliases:
  x: {}`, "no resolutions"},
		{"missing model", `aliases:
  x:
    resolutions:
      - provider: p`, "provider and model are required"},
		{"missing provider", `aliases:
  x:
    resolutions:
      - model: m`, "provider and model are required"},
		{"bad caps key", `aliases:
  x:
    resolutions: [{provider: p, model: m}]
    caps:
      "no-slash": [streaming]`, `caps key "no-slash"`},
		{"bad price key", `aliases:
  x:
    resolutions: [{provider: p, model: m}]
    prices:
      "no-slash":
        input_per_mtok: 1.0
        output_per_mtok: 2.0`, `prices key "no-slash"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := LoadYAML(strings.NewReader(c.doc))
			if err == nil {
				t.Fatalf("expected error for %s", c.name)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %q did not contain %q", err.Error(), c.want)
			}
		})
	}
}

func TestLoadYAML_DefaultCurrencyUSD(t *testing.T) {
	doc := `
aliases:
  x:
    resolutions: [{provider: p, model: m}]
    prices:
      p/m:
        input_per_mtok: 1.0
        output_per_mtok: 2.0
`
	reg, err := LoadYAML(strings.NewReader(doc))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	price, _ := reg.PriceFor("x", "p", "m")
	if price.Currency != "USD" {
		t.Errorf("expected default USD; got %q", price.Currency)
	}
}

func TestLoadYAML_RejectsInvalidYAML(t *testing.T) {
	_, err := LoadYAML(strings.NewReader(`aliases: { broken`))
	if err == nil {
		t.Fatal("expected unmarshal error")
	}
}

func TestMergeOverlay_OverlayReplacesBase(t *testing.T) {
	base, _ := LoadYAML(strings.NewReader(`
aliases:
  tier-1:
    resolutions: [{provider: anthropic-direct, model: opus}]
  fast:
    resolutions: [{provider: ollama, model: llama3.1}]
`))
	overlay, _ := LoadYAML(strings.NewReader(`
aliases:
  tier-1:
    resolutions: [{provider: openai-direct, model: o3}]
`))
	out := MergeOverlay(base, overlay)
	// fast survives from base
	if entry, err := out.Resolve("fast"); err != nil || entry.Resolutions[0].Provider != "ollama" {
		t.Errorf("fast not preserved: %v, %v", entry, err)
	}
	// tier-1 replaced by overlay
	entry, err := out.Resolve("tier-1")
	if err != nil {
		t.Fatalf("tier-1 lost after overlay: %v", err)
	}
	if entry.Resolutions[0].Provider != "openai-direct" {
		t.Errorf("overlay did not replace: %+v", entry.Resolutions)
	}
}
