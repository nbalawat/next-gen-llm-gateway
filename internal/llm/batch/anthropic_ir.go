package batch

import (
	"encoding/json"
	"fmt"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// irToAnthropicBody renders an ir.Request to Anthropic Messages wire
// JSON (without the streaming flag — batch entries are always synchronous
// from the upstream's perspective).
//
// This is a small subset of the chat adapter's renderer. We keep it
// inline here so the batch package has no dependency on the chat
// adapter package (which would risk an import cycle via the registry).
func irToAnthropicBody(req *ir.Request) ([]byte, error) {
	if req == nil {
		return nil, fmt.Errorf("batch: nil request")
	}
	maxTokens := 1024
	if req.MaxTokens != nil {
		maxTokens = *req.MaxTokens
	}
	body := map[string]any{
		"model":      req.Model,
		"max_tokens": maxTokens,
	}
	if len(req.System) > 0 {
		body["system"] = req.System
	}
	body["messages"] = req.Messages
	if len(req.Tools) > 0 {
		body["tools"] = req.Tools
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		body["top_p"] = *req.TopP
	}
	if req.TopK != nil {
		body["top_k"] = *req.TopK
	}
	if len(req.StopSequences) > 0 {
		body["stop_sequences"] = req.StopSequences
	}
	if len(req.Metadata) > 0 {
		body["metadata"] = req.Metadata
	}
	return json.Marshal(body)
}

// anthropicMessageToIR parses a JSON Anthropic Messages response into
// an ir.Response. Used by Results() when a per-request result is
// succeeded.
func anthropicMessageToIR(raw json.RawMessage) (*ir.Response, error) {
	var w struct {
		ID           string     `json:"id"`
		Type         string     `json:"type"`
		Role         string     `json:"role"`
		Model        string     `json:"model"`
		Content      ir.Content `json:"content"`
		StopReason   string     `json:"stop_reason"`
		StopSequence string     `json:"stop_sequence"`
		Usage        *ir.Usage  `json:"usage"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, fmt.Errorf("batch: parse anthropic message: %w", err)
	}
	role := ir.Role(w.Role)
	if !role.Valid() {
		role = ir.RoleAssistant
	}
	return &ir.Response{
		ID:           w.ID,
		Model:        w.Model,
		Role:         role,
		Content:      w.Content,
		StopReason:   w.StopReason,
		StopSequence: w.StopSequence,
		Usage:        w.Usage,
	}, nil
}
