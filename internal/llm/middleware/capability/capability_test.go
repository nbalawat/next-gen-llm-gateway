package capability

import (
	"errors"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/adapters/anthropic"
)

// newCapabilityProvider returns a real anthropic.Adapter configured
// only to advertise the given capabilities. The adapter has no live
// upstream URL because capability.Check never invokes it.
func newCapabilityProvider(name string, caps ir.CapabilitySet) *anthropic.Adapter {
	return anthropic.New(anthropic.Config{
		BaseURL:      "http://localhost:0",
		ProviderName: name,
		DefaultCaps:  caps,
	})
}

func TestCheck_PassesWhenAllDeclared(t *testing.T) {
	p := newCapabilityProvider("p", ir.NewCapabilitySet(ir.CapStreaming, ir.CapTools, ir.CapVision))
	req := &ir.Request{
		Model:        "x",
		Capabilities: ir.NewCapabilitySet(ir.CapStreaming, ir.CapTools),
	}
	if err := Check(req, p); err != nil {
		t.Fatalf("expected pass, got %v", err)
	}
}

func TestCheck_RefusesOnMissingCapability(t *testing.T) {
	p := newCapabilityProvider("p", ir.NewCapabilitySet(ir.CapStreaming))
	req := &ir.Request{
		Model:        "x",
		Capabilities: ir.NewCapabilitySet(ir.CapStreaming, ir.CapVision, ir.CapThinking),
	}
	err := Check(req, p)
	if err == nil {
		t.Fatal("expected refusal")
	}
	var mm *ir.CapabilityMismatch
	if !errors.As(err, &mm) {
		t.Fatalf("expected CapabilityMismatch, got %T", err)
	}
	if mm.Provider != "p" {
		t.Errorf("provider: %q", mm.Provider)
	}
	if len(mm.Missing) != 2 {
		t.Errorf("missing count: %d (%v)", len(mm.Missing), mm.Missing)
	}
}

func TestCheck_DegradeOptInBypassesRefusal(t *testing.T) {
	p := newCapabilityProvider("p", ir.NewCapabilitySet(ir.CapStreaming))
	req := &ir.Request{
		Model:        "x",
		Capabilities: ir.NewCapabilitySet(ir.CapVision),
		Metadata:     map[string]string{DegradeMetadataKey: DegradeAllow},
	}
	if err := Check(req, p); err != nil {
		t.Fatalf("expected pass with degrade opt-in, got %v", err)
	}
}

func TestCheck_NoRequiredCapsIsAlwaysOk(t *testing.T) {
	p := newCapabilityProvider("p", ir.NewCapabilitySet())
	req := &ir.Request{Model: "x"}
	if err := Check(req, p); err != nil {
		t.Fatalf("expected pass when no caps declared, got %v", err)
	}
}
