package gemini

import (
	"encoding/json"
	"fmt"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// wireResponse is the Gemini generateContent response body.
type wireResponse struct {
	Candidates    []wireCandidate `json:"candidates"`
	UsageMetadata *wireUsageMeta  `json:"usageMetadata,omitempty"`
	ModelVersion  string          `json:"modelVersion,omitempty"`
}

type wireCandidate struct {
	Content      wireContent `json:"content"`
	FinishReason string      `json:"finishReason,omitempty"`
	Index        int         `json:"index,omitempty"`
	SafetyRatings any        `json:"safetyRatings,omitempty"`
}

type wireUsageMeta struct {
	PromptTokenCount     int `json:"promptTokenCount"`
	CandidatesTokenCount int `json:"candidatesTokenCount"`
	TotalTokenCount      int `json:"totalTokenCount"`
	CachedContentTokenCount int `json:"cachedContentTokenCount,omitempty"`
}

func parseResponse(body []byte) (*ir.Response, error) {
	var w wireResponse
	if err := json.Unmarshal(body, &w); err != nil {
		return nil, fmt.Errorf("gemini: parse response: %w", err)
	}
	if len(w.Candidates) == 0 {
		return nil, fmt.Errorf("gemini: response has no candidates")
	}
	cand := w.Candidates[0]
	content, err := partsToContent(cand.Content.Parts)
	if err != nil {
		return nil, err
	}
	resp := &ir.Response{
		ID:         "", // Gemini does not assign per-message ids
		Model:      w.ModelVersion,
		Role:       ir.RoleAssistant,
		Content:    content,
		StopReason: mapFinishReason(cand.FinishReason),
	}
	if w.UsageMetadata != nil {
		resp.Usage = &ir.Usage{
			InputTokens:          w.UsageMetadata.PromptTokenCount,
			OutputTokens:         w.UsageMetadata.CandidatesTokenCount,
			CacheReadInputTokens: w.UsageMetadata.CachedContentTokenCount,
		}
	}
	return resp, nil
}

// partsToContent converts Gemini parts back into IR content blocks.
func partsToContent(parts []wirePart) (ir.Content, error) {
	out := make(ir.Content, 0, len(parts))
	for _, p := range parts {
		switch {
		case p.Text != "":
			out = append(out, &ir.TextBlock{Text: p.Text})
		case p.InlineData != nil:
			out = append(out, &ir.ImageBlock{Source: ir.ImageSource{
				Type:      "base64",
				MediaType: p.InlineData.MIMEType,
				Data:      p.InlineData.Data,
			}})
		case p.FileData != nil:
			out = append(out, &ir.ImageBlock{Source: ir.ImageSource{
				Type:      "url",
				MediaType: p.FileData.MIMEType,
				URL:       p.FileData.FileURI,
			}})
		case p.FunctionCall != nil:
			// Gemini doesn't issue stable call IDs across turns; synthesize one.
			out = append(out, &ir.ToolUseBlock{
				ID:    "gemfn_" + p.FunctionCall.Name,
				Name:  p.FunctionCall.Name,
				Input: p.FunctionCall.Args,
			})
		case p.FunctionResponse != nil:
			// Function responses are user-side; we don't normally see them
			// in assistant output, but be defensive.
			out = append(out, &ir.ToolResultBlock{
				ToolUseID: p.FunctionResponse.Name,
				Content:   ir.Content{&ir.TextBlock{Text: fmt.Sprintf("%v", p.FunctionResponse.Response)}},
			})
		}
	}
	return out, nil
}

// mapFinishReason translates Gemini's reason vocabulary into the IR.
func mapFinishReason(reason string) string {
	switch reason {
	case "STOP":
		return "end_turn"
	case "MAX_TOKENS":
		return "max_tokens"
	case "SAFETY":
		return "content_filter"
	case "RECITATION":
		return "content_filter"
	case "OTHER":
		return "other"
	case "TOOL_USE", "MALFORMED_FUNCTION_CALL":
		return "tool_use"
	case "":
		return ""
	}
	return reason
}
