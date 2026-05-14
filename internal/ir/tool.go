package ir

import (
	"encoding/json"
	"fmt"
)

// ToolDef is a tool the model may call. InputSchema is a JSON Schema
// object describing valid input. The IR keeps it as a free-form map
// (json.RawMessage on the wire) so we do not constrain JSON-Schema
// vocabularies at this layer.
type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"input_schema"`
}

// ToolChoiceKind is the tagged-union discriminator.
type ToolChoiceKind string

const (
	// ToolChoiceAuto lets the model decide whether and which to call.
	ToolChoiceAuto ToolChoiceKind = "auto"
	// ToolChoiceAny forces the model to call exactly one tool.
	ToolChoiceAny ToolChoiceKind = "any"
	// ToolChoiceTool pins the model to one named tool.
	ToolChoiceTool ToolChoiceKind = "tool"
	// ToolChoiceNone disables tools for this turn.
	ToolChoiceNone ToolChoiceKind = "none"
)

// ToolChoice is the IR's normalized tool-choice setting. The OpenAI and
// Anthropic wire shapes differ; both normalize to this.
type ToolChoice struct {
	Kind ToolChoiceKind `json:"kind"`
	// Name is required when Kind == ToolChoiceTool.
	Name string `json:"name,omitempty"`
}

func (tc ToolChoice) Validate() error {
	switch tc.Kind {
	case ToolChoiceAuto, ToolChoiceAny, ToolChoiceNone:
		if tc.Name != "" {
			return fmt.Errorf("ir: tool_choice kind %q does not take a name", tc.Kind)
		}
		return nil
	case ToolChoiceTool:
		if tc.Name == "" {
			return fmt.Errorf("ir: tool_choice kind %q requires a name", tc.Kind)
		}
		return nil
	default:
		return fmt.Errorf("ir: unknown tool_choice kind %q", tc.Kind)
	}
}

func (tc ToolChoice) MarshalJSON() ([]byte, error) {
	if err := tc.Validate(); err != nil {
		return nil, err
	}
	type alias ToolChoice
	return json.Marshal(alias(tc))
}
