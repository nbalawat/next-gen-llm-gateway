package openai

import (
	"encoding/json"
	"fmt"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// wireResponse is the non-streaming Chat Completions response.
type wireResponse struct {
	ID      string       `json:"id"`
	Object  string       `json:"object"`
	Model   string       `json:"model"`
	Choices []wireChoice `json:"choices"`
	Usage   *wireUsage   `json:"usage,omitempty"`
}

type wireChoice struct {
	Index        int                `json:"index"`
	Message      wireRespMessage    `json:"message"`
	FinishReason string             `json:"finish_reason"`
}

type wireRespMessage struct {
	Role      string         `json:"role"`
	Content   json.RawMessage `json:"content"`
	ToolCalls []wireToolCall `json:"tool_calls,omitempty"`
}

type wireUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

func parseResponse(body []byte) (*ir.Response, error) {
	var w wireResponse
	if err := json.Unmarshal(body, &w); err != nil {
		return nil, fmt.Errorf("openai: parse response: %w", err)
	}
	if len(w.Choices) == 0 {
		return nil, fmt.Errorf("openai: response has no choices")
	}
	choice := w.Choices[0]

	role := ir.Role(choice.Message.Role)
	if !role.Valid() {
		role = ir.RoleAssistant
	}

	var content ir.Content
	if len(choice.Message.Content) > 0 && string(choice.Message.Content) != "null" {
		c, err := decodeRespContent(choice.Message.Content)
		if err != nil {
			return nil, err
		}
		content = c
	}
	for _, tc := range choice.Message.ToolCalls {
		input := map[string]any{}
		if tc.Function.Arguments != "" {
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &input); err != nil {
				return nil, fmt.Errorf("openai: tool call %q arguments: %w", tc.ID, err)
			}
		}
		content = append(content, &ir.ToolUseBlock{
			ID:    tc.ID,
			Name:  tc.Function.Name,
			Input: input,
		})
	}

	resp := &ir.Response{
		ID:         w.ID,
		Model:      w.Model,
		Role:       role,
		Content:    content,
		StopReason: mapFinishReason(choice.FinishReason),
	}
	if w.Usage != nil {
		resp.Usage = &ir.Usage{
			InputTokens:  w.Usage.PromptTokens,
			OutputTokens: w.Usage.CompletionTokens,
		}
	}
	return resp, nil
}

// decodeRespContent handles the two legal shapes for response content:
//   "Hi"
//   [{"type":"text","text":"Hi"}, ...]
func decodeRespContent(raw json.RawMessage) (ir.Content, error) {
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case ' ', '\t', '\n', '\r':
			continue
		case '"':
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return nil, err
			}
			if s == "" {
				return nil, nil
			}
			return ir.Content{&ir.TextBlock{Text: s}}, nil
		case '[':
			var parts []map[string]any
			if err := json.Unmarshal(raw, &parts); err != nil {
				return nil, err
			}
			out := make(ir.Content, 0, len(parts))
			for _, p := range parts {
				if p["type"] == "text" {
					t, _ := p["text"].(string)
					out = append(out, &ir.TextBlock{Text: t})
				}
				// OpenAI assistant responses rarely include image_url parts;
				// we ignore unknown part types rather than failing the
				// whole response — the capability check would have
				// declared what we asked for.
			}
			return out, nil
		}
	}
	return nil, nil
}

// mapFinishReason translates OpenAI finish_reason to the IR's
// StopReason vocabulary (Anthropic-style).
func mapFinishReason(reason string) string {
	switch reason {
	case "stop":
		return "end_turn"
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	case "content_filter":
		return "content_filter"
	case "":
		return ""
	}
	return reason
}
