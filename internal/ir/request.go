package ir

// Request is the canonical in-memory representation of an LLM call,
// independent of any wire format. All ingress parsers produce a
// Request; all adapter renderers consume one.
type Request struct {
	// Model is either a logical alias or a concrete provider id.
	// Aliases are resolved by the model registry before adapter dispatch.
	Model string `json:"model"`

	// System is the system prompt as a list of typed content blocks.
	// Plain-text system prompts are wrapped in a single TextBlock by
	// the ingress parser. May be nil.
	System Content `json:"system,omitempty"`

	// Messages is the conversation turn-by-turn.
	Messages Messages `json:"messages"`

	// Tools the model may call. May be empty.
	Tools []ToolDef `json:"tools,omitempty"`

	// ToolChoice controls model tool-selection. nil = provider default.
	ToolChoice *ToolChoice `json:"tool_choice,omitempty"`

	// MaxTokens caps the response. Required by Anthropic; optional for
	// OpenAI/Gemini. Adapters substitute provider defaults when nil.
	MaxTokens *int `json:"max_tokens,omitempty"`

	// Temperature, TopP, TopK are standard sampling controls. All optional.
	Temperature *float64 `json:"temperature,omitempty"`
	TopP        *float64 `json:"top_p,omitempty"`
	TopK        *int     `json:"top_k,omitempty"`

	// StopSequences halts generation when emitted.
	StopSequences []string `json:"stop_sequences,omitempty"`

	// Stream selects SSE response mode. Defaults false.
	Stream bool `json:"stream,omitempty"`

	// Capabilities declares the capabilities this request requires.
	// The capability middleware compares this against the chosen
	// provider's declared capabilities.
	Capabilities CapabilitySet `json:"capabilities,omitempty"`

	// Ext carries provider-namespaced fields.
	Ext ProviderExtensions `json:"ext,omitempty"`

	// Metadata is free-form non-routing telemetry (request id, user
	// fingerprint for abuse rate-limiting, etc).
	Metadata map[string]string `json:"metadata,omitempty"`
}

// Response is the canonical in-memory representation of a completion.
// Wire-format-specific fields (Anthropic message id, OpenAI response
// id, Gemini candidate index) are normalized into this shape.
type Response struct {
	ID           string  `json:"id"`
	Model        string  `json:"model"`
	Role         Role    `json:"role"`
	Content      Content `json:"content"`
	StopReason   string  `json:"stop_reason,omitempty"`
	StopSequence string  `json:"stop_sequence,omitempty"`
	Usage        *Usage  `json:"usage,omitempty"`
}

// Usage is the token-accounting summary. Cache fields are populated
// when provider-side caching was active.
type Usage struct {
	InputTokens             int `json:"input_tokens"`
	OutputTokens            int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens,omitempty"`
}

// Add accumulates token counts (used by streaming consumers).
func (u *Usage) Add(other Usage) {
	u.InputTokens += other.InputTokens
	u.OutputTokens += other.OutputTokens
	u.CacheCreationInputTokens += other.CacheCreationInputTokens
	u.CacheReadInputTokens += other.CacheReadInputTokens
}
