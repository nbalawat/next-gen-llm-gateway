// Package ir defines the canonical Intermediate Representation for LLM
// requests and responses inside the gateway.
//
// All ingress wire formats (OpenAI Chat Completions, OpenAI Responses,
// Anthropic Messages) are parsed into an ir.Request. All provider adapters
// render an ir.Request into the provider's native wire format and project
// the response back into ir.Event streaming events.
//
// The model is content-block-shaped (modeled after Anthropic's typed
// content blocks) because that is the most expressive shape across the
// four supported provider families. OpenAI's flat string content and
// Gemini's parts both map cleanly upward; the reverse loses information.
//
// Non-portable provider-specific fields live in typed extension namespaces
// (ProviderExtensions) and are preserved end-to-end through middleware,
// applied only when routing to a matching provider family.
//
// Capability requirements declared on a Request are checked against each
// provider's declared capabilities; strict-refuse is the default behavior
// for mismatches (a CapabilityMismatch error is returned to the caller).
package ir
