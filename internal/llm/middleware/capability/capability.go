// Package capability implements the strict-refuse capability check.
//
// The check runs after request parsing and after model→provider resolution
// but before the adapter is invoked. If the request declares capabilities
// that the chosen provider does not declare, the check returns an
// *ir.CapabilityMismatch error.
//
// Per the design, the default is strict refuse. Callers may opt in to
// lossy fallback by setting the metadata key DegradeMetadataKey to the
// value DegradeAllow. (HTTP ingress maps a request header into this
// metadata key.) When degrade is allowed, the check returns nil and
// the dispatcher proceeds to the next provider in the alias preference
// list; the router decides whether to truly degrade or keep searching.
package capability

import (
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/adapters"
)

const (
	// DegradeMetadataKey is the IR metadata key consulted to opt in to
	// capability degrade.
	DegradeMetadataKey = "degrade"
	// DegradeAllow is the value indicating degrade is permitted.
	DegradeAllow = "allow"
	// DegradeHeader is the HTTP ingress header that maps onto the
	// metadata key.
	DegradeHeader = "X-Gateway-Degrade"
)

// Check verifies that the provider's declared capabilities cover the
// request's required capabilities. Returns *ir.CapabilityMismatch on
// strict-refuse; returns nil if there are no missing caps or if the
// caller opted in to degrade.
func Check(req *ir.Request, p adapters.Provider) error {
	if len(req.Capabilities) == 0 {
		return nil
	}
	declared := p.Capabilities(req.Model)
	missing := req.Capabilities.Missing(declared)
	if len(missing) == 0 {
		return nil
	}
	if req.Metadata[DegradeMetadataKey] == DegradeAllow {
		return nil
	}
	return &ir.CapabilityMismatch{
		RequestedModel: req.Model,
		Provider:       p.Name(),
		Missing:        missing,
		DegradeAllowed: true,
		DegradeHeader:  DegradeHeader,
	}
}
