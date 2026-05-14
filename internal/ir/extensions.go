package ir

// ProviderExtensions carries provider-specific request fields that have
// no portable analog across families. Each namespace is preserved
// end-to-end through middleware and applied only when an adapter for
// that family is selected. Non-empty namespaces from non-matching
// families are silently ignored by the renderer (warnings are surfaced
// in audit, not in the response).
type ProviderExtensions struct {
	Anthropic *AnthropicExt `json:"anthropic,omitempty"`
	OpenAI    *OpenAIExt    `json:"openai,omitempty"`
	Gemini    *GeminiExt    `json:"gemini,omitempty"`
}

// AnthropicExt holds Anthropic-only request fields that do not portably
// map onto OpenAI or Gemini.
type AnthropicExt struct {
	// Beta headers to forward, e.g. "messages-2023-12-15".
	Betas []string `json:"betas,omitempty"`

	// ServiceTier hints provider-side routing (e.g. "auto", "standard_only").
	ServiceTier string `json:"service_tier,omitempty"`

	// Container is the runtime-environment hint used by built-in tools.
	Container *AnthropicContainer `json:"container,omitempty"`
}

type AnthropicContainer struct {
	Type string `json:"type"`
}

// OpenAIExt holds OpenAI-only request fields.
type OpenAIExt struct {
	// ReasoningEffort is the o-series knob: "low" | "medium" | "high".
	ReasoningEffort string `json:"reasoning_effort,omitempty"`

	// ResponseFormat is OpenAI's structured-output spec.
	// Carried as raw map so we do not over-constrain the schema.
	ResponseFormat map[string]any `json:"response_format,omitempty"`

	// LogitBias is per-token bias.
	LogitBias map[string]int `json:"logit_bias,omitempty"`

	// Seed for deterministic sampling.
	Seed *int64 `json:"seed,omitempty"`

	// FrequencyPenalty and PresencePenalty per OpenAI Chat Completions.
	FrequencyPenalty *float64 `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float64 `json:"presence_penalty,omitempty"`
}

// GeminiExt holds Google Gemini-only request fields.
type GeminiExt struct {
	// SafetySettings is forwarded verbatim to the safetySettings field.
	SafetySettings []GeminiSafetySetting `json:"safety_settings,omitempty"`

	// CachedContentRef references a pre-created cachedContents resource.
	// Lifecycle (create/refresh/evict) is managed by the gateway on
	// behalf of the tenant; this field is the opaque resource name.
	CachedContentRef string `json:"cached_content_ref,omitempty"`

	// CandidateCount: number of candidate responses to request.
	CandidateCount *int32 `json:"candidate_count,omitempty"`
}

type GeminiSafetySetting struct {
	Category  string `json:"category"`
	Threshold string `json:"threshold"`
}
