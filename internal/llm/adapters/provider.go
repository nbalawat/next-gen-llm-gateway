// Package adapters defines the Provider interface that every LLM
// upstream integration implements. Adapters preserve provider-native
// fields and never lossily normalize; they translate to/from the IR
// with no semantic compression.
package adapters

import (
	"context"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// HTTPStatusError lets the router classify upstream HTTP failures
// uniformly across adapters without knowing the concrete error type.
// Adapter APIError types implement this.
type HTTPStatusError interface {
	error
	HTTPStatus() int
}

// Provider is the interface every LLM upstream implements.
//
// Adapter implementations are responsible for:
//   - Rendering ir.Request to the provider's wire format.
//   - Parsing the provider's response back into IR (events or Response).
//   - Declaring per-model capabilities so the capability middleware can
//     refuse mismatches before dispatch.
//   - Honoring provider extensions in ir.Request.Ext that match this
//     provider family.
//
// Adapters MUST NOT silently drop or downgrade fields. Anything the
// adapter cannot honor results in an error that propagates upward.
type Provider interface {
	// Name is the stable provider identifier ("anthropic-direct",
	// "openai-direct", "gemini-aistudio", "ollama").
	Name() string

	// Capabilities returns the capability set this provider declares
	// for the named model. Used by the capability middleware to refuse
	// mismatched requests before dispatch.
	Capabilities(model string) ir.CapabilitySet

	// Invoke executes a non-streaming completion.
	Invoke(ctx context.Context, req *ir.Request) (*ir.Response, error)

	// Stream executes a streaming completion. On success, returns a
	// channel of IR events that the caller must drain. The channel is
	// closed when the stream ends. Errors that prevent the stream from
	// starting are returned directly; errors that occur mid-stream are
	// emitted as ir.ErrorEvt and the channel is closed.
	Stream(ctx context.Context, req *ir.Request) (<-chan ir.Event, error)
}
