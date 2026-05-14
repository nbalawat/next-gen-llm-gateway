package openai

import (
	"encoding/json"
	"fmt"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// wireRequest is the inbound /v1/chat/completions body.
type wireRequest struct {
	Model       string          `json:"model"`
	Messages    []wireMessage   `json:"messages"`
	MaxTokens   *int            `json:"max_tokens,omitempty"`
	Temperature *float64        `json:"temperature,omitempty"`
	TopP        *float64        `json:"top_p,omitempty"`
	Stop        json.RawMessage `json:"stop,omitempty"`
	Stream      bool            `json:"stream,omitempty"`

	Tools      []wireTool      `json:"tools,omitempty"`
	ToolChoice json.RawMessage `json:"tool_choice,omitempty"`

	Seed             *int64          `json:"seed,omitempty"`
	FrequencyPenalty *float64        `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float64        `json:"presence_penalty,omitempty"`
	LogitBias        map[string]int  `json:"logit_bias,omitempty"`
	ResponseFormat   map[string]any  `json:"response_format,omitempty"`
	ReasoningEffort  string          `json:"reasoning_effort,omitempty"`
	User             string          `json:"user,omitempty"`
}

type wireMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	Name       string          `json:"name,omitempty"`
	ToolCalls  []wireToolCall  `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
}

type wireToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type wireTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description,omitempty"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

// parseRequest converts the inbound OpenAI Chat Completions wire format
// into the canonical IR. Translations performed:
//   - {"role":"system",...} messages are collected into IR.System
//     content (multiple are concatenated with two newlines).
//   - {"role":"tool",...} messages become ToolResultBlock entries in
//     the next user message (or a fresh one if none follows).
//   - Assistant messages with tool_calls become Assistant Content
//     containing ToolUseBlock entries (with structured input maps).
//   - Multimodal content arrays (text + image_url parts) become
//     mixed Content of TextBlock and ImageBlock.
func parseRequest(body []byte) (*ir.Request, error) {
	var w wireRequest
	if err := json.Unmarshal(body, &w); err != nil {
		return nil, fmt.Errorf("openai ingress: invalid JSON: %w", err)
	}
	if w.Model == "" {
		return nil, fmt.Errorf("openai ingress: model is required")
	}
	if len(w.Messages) == 0 {
		return nil, fmt.Errorf("openai ingress: messages is required")
	}

	req := &ir.Request{
		Model:        w.Model,
		MaxTokens:    w.MaxTokens,
		Temperature:  w.Temperature,
		TopP:         w.TopP,
		Stream:       w.Stream,
		Capabilities: ir.NewCapabilitySet(),
	}
	if w.Stream {
		req.Capabilities.Add(ir.CapStreaming)
	}
	if err := decodeStop(w.Stop, &req.StopSequences); err != nil {
		return nil, fmt.Errorf("openai ingress: stop: %w", err)
	}

	// OpenAI extensions.
	ext := &ir.OpenAIExt{
		Seed:             w.Seed,
		FrequencyPenalty: w.FrequencyPenalty,
		PresencePenalty:  w.PresencePenalty,
		LogitBias:        w.LogitBias,
		ResponseFormat:   w.ResponseFormat,
		ReasoningEffort:  w.ReasoningEffort,
	}
	if !isZeroOpenAIExt(*ext) {
		req.Ext.OpenAI = ext
	}
	if w.ReasoningEffort != "" {
		req.Capabilities.Add(ir.CapThinking)
	}
	if w.ResponseFormat != nil {
		req.Capabilities.Add(ir.CapStructuredOutput)
	}

	// Tools.
	for _, t := range w.Tools {
		req.Tools = append(req.Tools, ir.ToolDef{
			Name:        t.Function.Name,
			Description: t.Function.Description,
			InputSchema: t.Function.Parameters,
		})
	}
	if len(req.Tools) > 0 {
		req.Capabilities.Add(ir.CapTools)
	}
	if len(w.ToolChoice) > 0 {
		tc, err := decodeToolChoice(w.ToolChoice)
		if err != nil {
			return nil, fmt.Errorf("openai ingress: tool_choice: %w", err)
		}
		req.ToolChoice = tc
	}

	// Walk messages: collect system into Request.System; coalesce tool
	// results into the subsequent user message (or stage them for the
	// next user turn). This is the inverse of the adapter's renderer.
	var systemTexts []string
	var pendingToolResults []*ir.ToolResultBlock

	for i, m := range w.Messages {
		switch m.Role {
		case "system", "developer":
			s, err := decodeMessageContentAsText(m.Content)
			if err != nil {
				return nil, fmt.Errorf("openai ingress: message %d (system): %w", i, err)
			}
			systemTexts = append(systemTexts, s)
		case "user":
			c, err := decodeMessageContent(m.Content)
			if err != nil {
				return nil, fmt.Errorf("openai ingress: message %d (user): %w", i, err)
			}
			full := ir.Content{}
			for _, tr := range pendingToolResults {
				full = append(full, tr)
			}
			pendingToolResults = nil
			full = append(full, c...)
			req.Messages = append(req.Messages, ir.Message{Role: ir.RoleUser, Content: full})
		case "assistant":
			content, err := assistantContent(m)
			if err != nil {
				return nil, fmt.Errorf("openai ingress: message %d (assistant): %w", i, err)
			}
			req.Messages = append(req.Messages, ir.Message{Role: ir.RoleAssistant, Content: content})
		case "tool":
			text, err := decodeMessageContentAsText(m.Content)
			if err != nil {
				return nil, fmt.Errorf("openai ingress: message %d (tool): %w", i, err)
			}
			if m.ToolCallID == "" {
				return nil, fmt.Errorf("openai ingress: message %d: tool message missing tool_call_id", i)
			}
			pendingToolResults = append(pendingToolResults, &ir.ToolResultBlock{
				ToolUseID: m.ToolCallID,
				Content:   ir.Content{&ir.TextBlock{Text: text}},
			})
		case "function":
			return nil, fmt.Errorf("openai ingress: message %d: legacy function role not supported; use tool role with tool_call_id", i)
		default:
			return nil, fmt.Errorf("openai ingress: message %d: unsupported role %q", i, m.Role)
		}
	}

	// Tool results dangling at the very end: append as a final user message.
	if len(pendingToolResults) > 0 {
		content := ir.Content{}
		for _, tr := range pendingToolResults {
			content = append(content, tr)
		}
		req.Messages = append(req.Messages, ir.Message{Role: ir.RoleUser, Content: content})
	}

	if len(systemTexts) > 0 {
		joined := joinNonEmpty(systemTexts, "\n\n")
		req.System = ir.Content{&ir.TextBlock{Text: joined}}
	}

	// Infer vision capability after parsing content.
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if _, ok := b.(*ir.ImageBlock); ok {
				req.Capabilities.Add(ir.CapVision)
			}
		}
	}

	return req, nil
}

func assistantContent(m wireMessage) (ir.Content, error) {
	var out ir.Content
	if len(m.Content) > 0 && string(m.Content) != "null" {
		c, err := decodeMessageContent(m.Content)
		if err != nil {
			return nil, err
		}
		out = append(out, c...)
	}
	for _, tc := range m.ToolCalls {
		input := map[string]any{}
		if tc.Function.Arguments != "" {
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &input); err != nil {
				return nil, fmt.Errorf("tool_call %q arguments: %w", tc.ID, err)
			}
		}
		out = append(out, &ir.ToolUseBlock{
			ID:    tc.ID,
			Name:  tc.Function.Name,
			Input: input,
		})
	}
	return out, nil
}

// decodeMessageContent handles both content forms:
//   "Hi"
//   [{"type":"text","text":"Hi"}, {"type":"image_url","image_url":{"url":"..."}}]
func decodeMessageContent(raw json.RawMessage) (ir.Content, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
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
			var parts []json.RawMessage
			if err := json.Unmarshal(raw, &parts); err != nil {
				return nil, err
			}
			out := make(ir.Content, 0, len(parts))
			for _, raw := range parts {
				var probe struct {
					Type     string `json:"type"`
					Text     string `json:"text"`
					ImageURL *struct {
						URL string `json:"url"`
					} `json:"image_url,omitempty"`
				}
				if err := json.Unmarshal(raw, &probe); err != nil {
					return nil, err
				}
				switch probe.Type {
				case "text":
					out = append(out, &ir.TextBlock{Text: probe.Text})
				case "image_url":
					if probe.ImageURL == nil {
						return nil, fmt.Errorf("image_url part missing image_url")
					}
					ib, err := imageBlockFromURL(probe.ImageURL.URL)
					if err != nil {
						return nil, err
					}
					out = append(out, ib)
				default:
					return nil, fmt.Errorf("unsupported content part type %q", probe.Type)
				}
			}
			return out, nil
		}
	}
	return nil, fmt.Errorf("content must be a string or array")
}

// decodeMessageContentAsText extracts a single string out of content,
// concatenating typed parts if necessary. Used for system and tool roles.
func decodeMessageContentAsText(raw json.RawMessage) (string, error) {
	c, err := decodeMessageContent(raw)
	if err != nil {
		return "", err
	}
	var s string
	for _, b := range c {
		if t, ok := b.(*ir.TextBlock); ok {
			s += t.Text
		}
	}
	return s, nil
}

// imageBlockFromURL constructs an ImageBlock from an image_url which
// may be either an https URL or a data: URI (base64).
func imageBlockFromURL(url string) (*ir.ImageBlock, error) {
	if len(url) > 5 && url[:5] == "data:" {
		// data:<mediatype>;base64,<data>
		semi := indexByte(url, ';')
		comma := indexByte(url, ',')
		if semi < 0 || comma < 0 || comma < semi {
			return nil, fmt.Errorf("malformed data URI")
		}
		media := url[5:semi]
		data := url[comma+1:]
		return &ir.ImageBlock{Source: ir.ImageSource{Type: "base64", MediaType: media, Data: data}}, nil
	}
	return &ir.ImageBlock{Source: ir.ImageSource{Type: "url", URL: url}}, nil
}

func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}

func decodeStop(raw json.RawMessage, out *[]string) error {
	if len(raw) == 0 {
		return nil
	}
	// stop can be a string OR an array of strings.
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case ' ', '\t', '\n', '\r':
			continue
		case '"':
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return err
			}
			*out = []string{s}
			return nil
		case '[':
			var arr []string
			if err := json.Unmarshal(raw, &arr); err != nil {
				return err
			}
			*out = arr
			return nil
		}
	}
	return nil
}

func decodeToolChoice(raw json.RawMessage) (*ir.ToolChoice, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case ' ', '\t', '\n', '\r':
			continue
		case '"':
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return nil, err
			}
			switch s {
			case "auto":
				return &ir.ToolChoice{Kind: ir.ToolChoiceAuto}, nil
			case "required":
				return &ir.ToolChoice{Kind: ir.ToolChoiceAny}, nil
			case "none":
				return &ir.ToolChoice{Kind: ir.ToolChoiceNone}, nil
			default:
				return nil, fmt.Errorf("unknown tool_choice string %q", s)
			}
		case '{':
			var obj struct {
				Type     string `json:"type"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			}
			if err := json.Unmarshal(raw, &obj); err != nil {
				return nil, err
			}
			if obj.Type != "function" || obj.Function.Name == "" {
				return nil, fmt.Errorf("tool_choice object must be {type:'function', function:{name:...}}")
			}
			return &ir.ToolChoice{Kind: ir.ToolChoiceTool, Name: obj.Function.Name}, nil
		}
	}
	return nil, nil
}

func joinNonEmpty(parts []string, sep string) string {
	out := ""
	for _, p := range parts {
		if p == "" {
			continue
		}
		if out != "" {
			out += sep
		}
		out += p
	}
	return out
}

func isZeroOpenAIExt(e ir.OpenAIExt) bool {
	return e.ReasoningEffort == "" &&
		e.Seed == nil &&
		e.FrequencyPenalty == nil &&
		e.PresencePenalty == nil &&
		len(e.LogitBias) == 0 &&
		e.ResponseFormat == nil
}
