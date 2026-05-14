package ir

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Capability names a discrete model/provider capability that a Request
// may require and a provider may declare. Strict-refuse is the default
// behavior when a required capability is not declared by the chosen
// provider.
type Capability string

const (
	// CapStreaming: the call must support SSE-style incremental output.
	CapStreaming Capability = "streaming"
	// CapVision: image inputs are part of the request.
	CapVision Capability = "vision"
	// CapAudio: audio inputs are part of the request.
	CapAudio Capability = "audio"
	// CapVideo: video inputs are part of the request.
	CapVideo Capability = "video"
	// CapTools: function/tool calling is requested.
	CapTools Capability = "tools"
	// CapParallelTools: model may emit multiple tool_use in one turn.
	CapParallelTools Capability = "parallel_tools"
	// CapThinking: extended-thinking / reasoning blocks expected.
	CapThinking Capability = "thinking"
	// CapStructuredOutput: response_format with a JSON Schema must be enforced.
	CapStructuredOutput Capability = "structured_output"
	// CapPromptCacheBreakpoints: provider honors explicit cache markers.
	CapPromptCacheBreakpoints Capability = "prompt_cache_breakpoints"
	// CapLogprobs: token-level logprobs requested.
	CapLogprobs Capability = "logprobs"
	// CapCitations: Anthropic-style citation output.
	CapCitations Capability = "citations"
	// CapDocuments: native document input (vs OCR'd image).
	CapDocuments Capability = "documents"
)

// CapabilitySet is an unordered set of capabilities. JSON form is a
// sorted array for stable output.
type CapabilitySet map[Capability]struct{}

func NewCapabilitySet(caps ...Capability) CapabilitySet {
	s := make(CapabilitySet, len(caps))
	for _, c := range caps {
		s[c] = struct{}{}
	}
	return s
}

func (s CapabilitySet) Has(c Capability) bool {
	_, ok := s[c]
	return ok
}

func (s CapabilitySet) Add(c Capability) {
	s[c] = struct{}{}
}

// Missing returns capabilities in s that are not in declared.
func (s CapabilitySet) Missing(declared CapabilitySet) []Capability {
	var out []Capability
	for c := range s {
		if !declared.Has(c) {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (s CapabilitySet) MarshalJSON() ([]byte, error) {
	list := make([]string, 0, len(s))
	for c := range s {
		list = append(list, string(c))
	}
	sort.Strings(list)
	return json.Marshal(list)
}

func (s *CapabilitySet) UnmarshalJSON(data []byte) error {
	var list []string
	if err := json.Unmarshal(data, &list); err != nil {
		return fmt.Errorf("ir: capability set must be a JSON array: %w", err)
	}
	out := make(CapabilitySet, len(list))
	for _, name := range list {
		out[Capability(name)] = struct{}{}
	}
	*s = out
	return nil
}

// CapabilityMismatch is the structured error returned to callers when
// strict-refuse fires.
type CapabilityMismatch struct {
	RequestedModel  string       `json:"requested_model"`
	ResolvedAlias   string       `json:"resolved_alias,omitempty"`
	Provider        string       `json:"provider"`
	Missing         []Capability `json:"missing"`
	DegradeAllowed  bool         `json:"degrade_allowed"`
	DegradeHeader   string       `json:"degrade_header"`
}

func (e *CapabilityMismatch) Error() string {
	missing := make([]string, len(e.Missing))
	for i, c := range e.Missing {
		missing[i] = string(c)
	}
	return fmt.Sprintf(
		"capability mismatch: provider %q is missing [%s] for model %q",
		e.Provider, strings.Join(missing, ", "), e.RequestedModel,
	)
}
