package anthropic

import (
	"encoding/json"
	"fmt"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// wireRequest is the Anthropic Messages request body shape.
// Field tags match the public Anthropic API.
type wireRequest struct {
	Model         string             `json:"model"`
	MaxTokens     int                `json:"max_tokens"`
	System        json.RawMessage    `json:"system,omitempty"`
	Messages      []wireMessage      `json:"messages"`
	Tools         []ir.ToolDef       `json:"tools,omitempty"`
	ToolChoice    *wireToolChoice    `json:"tool_choice,omitempty"`
	Temperature   *float64           `json:"temperature,omitempty"`
	TopP          *float64           `json:"top_p,omitempty"`
	TopK          *int               `json:"top_k,omitempty"`
	StopSequences []string           `json:"stop_sequences,omitempty"`
	Stream        bool               `json:"stream,omitempty"`
	ServiceTier   string             `json:"service_tier,omitempty"`
	Metadata      map[string]string  `json:"metadata,omitempty"`
}

type wireMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type wireToolChoice struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}

// renderRequest converts an IR Request into the Anthropic wire body.
// MaxTokens is required by Anthropic; we substitute a sensible default
// when the caller did not set it.
func renderRequest(req *ir.Request, stream bool) ([]byte, error) {
	if req.Model == "" {
		return nil, fmt.Errorf("anthropic: model is required")
	}
	if len(req.Messages) == 0 {
		return nil, fmt.Errorf("anthropic: messages is required and must be non-empty")
	}

	maxTokens := 1024
	if req.MaxTokens != nil {
		maxTokens = *req.MaxTokens
	}

	w := wireRequest{
		Model:         req.Model,
		MaxTokens:     maxTokens,
		Tools:         req.Tools,
		Temperature:   req.Temperature,
		TopP:          req.TopP,
		TopK:          req.TopK,
		StopSequences: req.StopSequences,
		Stream:        stream,
		Metadata:      req.Metadata,
	}

	if len(req.System) > 0 {
		raw, err := json.Marshal(req.System)
		if err != nil {
			return nil, fmt.Errorf("anthropic: render system: %w", err)
		}
		w.System = raw
	}

	w.Messages = make([]wireMessage, len(req.Messages))
	for i, m := range req.Messages {
		content, err := json.Marshal(m.Content)
		if err != nil {
			return nil, fmt.Errorf("anthropic: render message %d: %w", i, err)
		}
		w.Messages[i] = wireMessage{Role: string(m.Role), Content: content}
	}

	if req.ToolChoice != nil {
		wtc, err := toWireToolChoice(*req.ToolChoice)
		if err != nil {
			return nil, err
		}
		w.ToolChoice = &wtc
	}

	if req.Ext.Anthropic != nil {
		w.ServiceTier = req.Ext.Anthropic.ServiceTier
	}

	return json.Marshal(w)
}

func toWireToolChoice(tc ir.ToolChoice) (wireToolChoice, error) {
	switch tc.Kind {
	case ir.ToolChoiceAuto:
		return wireToolChoice{Type: "auto"}, nil
	case ir.ToolChoiceAny:
		return wireToolChoice{Type: "any"}, nil
	case ir.ToolChoiceNone:
		// Anthropic models "none" by simply omitting tools; the gateway
		// is responsible for stripping tools when this is set. We
		// return an explicit "none" type which Anthropic accepts on
		// modern API versions.
		return wireToolChoice{Type: "none"}, nil
	case ir.ToolChoiceTool:
		return wireToolChoice{Type: "tool", Name: tc.Name}, nil
	default:
		return wireToolChoice{}, fmt.Errorf("anthropic: unsupported tool_choice kind %q", tc.Kind)
	}
}
