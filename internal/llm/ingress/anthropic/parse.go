package anthropic

import (
	"encoding/json"
	"fmt"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// wireRequest is the inbound Anthropic Messages request. We accept both
// string and array forms for system and message content, per the public
// API.
type wireRequest struct {
	Model     string          `json:"model"`
	MaxTokens *int            `json:"max_tokens,omitempty"`
	System    json.RawMessage `json:"system,omitempty"`
	Messages  []wireMessage   `json:"messages"`

	Tools         []ir.ToolDef    `json:"tools,omitempty"`
	ToolChoice    *wireToolChoice `json:"tool_choice,omitempty"`
	Temperature   *float64        `json:"temperature,omitempty"`
	TopP          *float64        `json:"top_p,omitempty"`
	TopK          *int            `json:"top_k,omitempty"`
	StopSequences []string        `json:"stop_sequences,omitempty"`
	Stream        bool            `json:"stream,omitempty"`

	ServiceTier string            `json:"service_tier,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

type wireMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type wireToolChoice struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}

// parseRequest decodes an inbound Anthropic Messages request body into
// an IR Request. Both string-content and array-content forms are
// accepted; arrays preserve typed content blocks (image, tool_use,
// thinking, etc).
func parseRequest(body []byte) (*ir.Request, error) {
	var w wireRequest
	if err := json.Unmarshal(body, &w); err != nil {
		return nil, fmt.Errorf("anthropic ingress: invalid JSON: %w", err)
	}
	if w.Model == "" {
		return nil, fmt.Errorf("anthropic ingress: model is required")
	}
	if len(w.Messages) == 0 {
		return nil, fmt.Errorf("anthropic ingress: messages is required and must be non-empty")
	}

	req := &ir.Request{
		Model:         w.Model,
		MaxTokens:     w.MaxTokens,
		Tools:         w.Tools,
		Temperature:   w.Temperature,
		TopP:          w.TopP,
		TopK:          w.TopK,
		StopSequences: w.StopSequences,
		Stream:        w.Stream,
		Metadata:      w.Metadata,
		Capabilities:  ir.NewCapabilitySet(),
	}
	if req.Stream {
		req.Capabilities.Add(ir.CapStreaming)
	}

	if len(w.System) > 0 {
		sys, err := decodeContent(w.System)
		if err != nil {
			return nil, fmt.Errorf("anthropic ingress: system: %w", err)
		}
		req.System = sys
	}

	req.Messages = make(ir.Messages, len(w.Messages))
	for i, m := range w.Messages {
		role := ir.Role(m.Role)
		if !role.Valid() {
			return nil, fmt.Errorf("anthropic ingress: message %d: invalid role %q", i, m.Role)
		}
		content, err := decodeContent(m.Content)
		if err != nil {
			return nil, fmt.Errorf("anthropic ingress: message %d: %w", i, err)
		}
		req.Messages[i] = ir.Message{Role: role, Content: content}
		// Capability inference: scan content for blocks that require caps.
		for _, b := range content {
			switch b.(type) {
			case *ir.ImageBlock:
				req.Capabilities.Add(ir.CapVision)
			case *ir.ToolUseBlock, *ir.ToolResultBlock:
				req.Capabilities.Add(ir.CapTools)
			case *ir.ThinkingBlock:
				req.Capabilities.Add(ir.CapThinking)
			case *ir.DocumentBlock:
				req.Capabilities.Add(ir.CapDocuments)
			}
		}
	}

	if len(w.Tools) > 0 {
		req.Capabilities.Add(ir.CapTools)
	}

	if w.ToolChoice != nil {
		tc, err := fromWireToolChoice(*w.ToolChoice)
		if err != nil {
			return nil, fmt.Errorf("anthropic ingress: tool_choice: %w", err)
		}
		req.ToolChoice = &tc
	}

	if w.ServiceTier != "" {
		req.Ext.Anthropic = &ir.AnthropicExt{ServiceTier: w.ServiceTier}
	}

	return req, nil
}

// decodeContent handles both legal Anthropic content shapes:
//   "content": "Hi"
//   "content": [{"type":"text","text":"Hi"}, ...]
func decodeContent(raw json.RawMessage) (ir.Content, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	// Peek at first non-whitespace byte.
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case ' ', '\t', '\n', '\r':
			continue
		case '"':
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return nil, fmt.Errorf("decode string content: %w", err)
			}
			return ir.Content{&ir.TextBlock{Text: s}}, nil
		case '[':
			var c ir.Content
			if err := json.Unmarshal(raw, &c); err != nil {
				return nil, fmt.Errorf("decode array content: %w", err)
			}
			return c, nil
		default:
			return nil, fmt.Errorf("content must be string or array")
		}
	}
	return nil, nil
}

func fromWireToolChoice(tc wireToolChoice) (ir.ToolChoice, error) {
	switch tc.Type {
	case "auto":
		return ir.ToolChoice{Kind: ir.ToolChoiceAuto}, nil
	case "any":
		return ir.ToolChoice{Kind: ir.ToolChoiceAny}, nil
	case "tool":
		if tc.Name == "" {
			return ir.ToolChoice{}, fmt.Errorf("tool_choice type 'tool' requires name")
		}
		return ir.ToolChoice{Kind: ir.ToolChoiceTool, Name: tc.Name}, nil
	case "none":
		return ir.ToolChoice{Kind: ir.ToolChoiceNone}, nil
	default:
		return ir.ToolChoice{}, fmt.Errorf("unknown tool_choice type %q", tc.Type)
	}
}
