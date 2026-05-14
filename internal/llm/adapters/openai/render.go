package openai

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// wireRequest is the OpenAI Chat Completions request body shape.
type wireRequest struct {
	Model       string         `json:"model"`
	Messages    []wireMessage  `json:"messages"`
	MaxTokens   *int           `json:"max_tokens,omitempty"`
	Temperature *float64       `json:"temperature,omitempty"`
	TopP        *float64       `json:"top_p,omitempty"`
	Stop        []string       `json:"stop,omitempty"`
	Stream      bool           `json:"stream,omitempty"`
	StreamOpts  *streamOptions `json:"stream_options,omitempty"`

	Tools      []wireTool       `json:"tools,omitempty"`
	ToolChoice json.RawMessage  `json:"tool_choice,omitempty"`

	Seed             *int64          `json:"seed,omitempty"`
	FrequencyPenalty *float64        `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float64        `json:"presence_penalty,omitempty"`
	LogitBias        map[string]int  `json:"logit_bias,omitempty"`
	ResponseFormat   map[string]any  `json:"response_format,omitempty"`
	ReasoningEffort  string          `json:"reasoning_effort,omitempty"`
	User             string          `json:"user,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage,omitempty"`
}

// wireMessage uses json.RawMessage for content because OpenAI accepts
// either a string or an array of typed parts.
type wireMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"`
	Name       string          `json:"name,omitempty"`
	ToolCalls  []wireToolCall  `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
}

type wireToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function wireFunctionCall `json:"function"`
}

type wireFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type wireTool struct {
	Type     string       `json:"type"`
	Function wireFunction `json:"function"`
}

type wireFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters"`
}

// renderRequest converts IR Request -> OpenAI Chat Completions body.
//
// Key translations:
//   - IR.System (Content blocks) -> a leading {"role":"system",...} message.
//     Multiple system text blocks are concatenated with \n\n; non-text
//     system blocks are not representable in OpenAI and return an error.
//   - IR.Messages with ToolUseBlock in assistant content -> assistant
//     message with tool_calls; ToolResultBlock in user content -> a
//     synthesized {"role":"tool", ...} message split out by tool_use_id.
//   - IR.ToolChoice -> OpenAI's tagged shape.
func renderRequest(req *ir.Request, stream bool) ([]byte, error) {
	if req.Model == "" {
		return nil, fmt.Errorf("openai: model is required")
	}
	if len(req.Messages) == 0 {
		return nil, fmt.Errorf("openai: messages required")
	}

	w := wireRequest{
		Model:         req.Model,
		MaxTokens:     req.MaxTokens,
		Temperature:   req.Temperature,
		TopP:          req.TopP,
		Stop:          req.StopSequences,
		Stream:        stream,
	}
	if stream {
		w.StreamOpts = &streamOptions{IncludeUsage: true}
	}

	if req.Ext.OpenAI != nil {
		w.Seed = req.Ext.OpenAI.Seed
		w.FrequencyPenalty = req.Ext.OpenAI.FrequencyPenalty
		w.PresencePenalty = req.Ext.OpenAI.PresencePenalty
		w.LogitBias = req.Ext.OpenAI.LogitBias
		w.ResponseFormat = req.Ext.OpenAI.ResponseFormat
		w.ReasoningEffort = req.Ext.OpenAI.ReasoningEffort
	}

	// Tools.
	for _, td := range req.Tools {
		w.Tools = append(w.Tools, wireTool{
			Type: "function",
			Function: wireFunction{
				Name:        td.Name,
				Description: td.Description,
				Parameters:  td.InputSchema,
			},
		})
	}
	if req.ToolChoice != nil {
		tc, err := renderToolChoice(*req.ToolChoice)
		if err != nil {
			return nil, err
		}
		w.ToolChoice = tc
	}

	// Messages: system first.
	if len(req.System) > 0 {
		text, err := concatTextBlocks(req.System)
		if err != nil {
			return nil, fmt.Errorf("openai: render system: %w", err)
		}
		raw, _ := json.Marshal(text)
		w.Messages = append(w.Messages, wireMessage{Role: "system", Content: raw})
	}

	for i, m := range req.Messages {
		msgs, err := renderMessage(m)
		if err != nil {
			return nil, fmt.Errorf("openai: render message %d: %w", i, err)
		}
		w.Messages = append(w.Messages, msgs...)
	}

	return json.Marshal(w)
}

// renderMessage converts one IR Message into one or more OpenAI wire
// messages. A user message containing tool_result blocks splits into
// per-tool-call "tool" messages.
func renderMessage(m ir.Message) ([]wireMessage, error) {
	switch m.Role {
	case ir.RoleUser:
		return renderUserMessage(m.Content)
	case ir.RoleAssistant:
		return renderAssistantMessage(m.Content)
	}
	return nil, fmt.Errorf("unexpected role %q", m.Role)
}

func renderUserMessage(content ir.Content) ([]wireMessage, error) {
	// Split tool_results from regular content.
	var regular ir.Content
	var toolResults []*ir.ToolResultBlock
	for _, b := range content {
		switch v := b.(type) {
		case *ir.ToolResultBlock:
			toolResults = append(toolResults, v)
		default:
			regular = append(regular, b)
		}
	}

	out := make([]wireMessage, 0, len(toolResults)+1)

	// Tool result messages first (so they precede the next user turn
	// in conversational order — matching the IR convention that puts
	// tool results inside the user turn that follows the tool calls).
	for _, tr := range toolResults {
		text, err := concatTextBlocks(tr.Content)
		if err != nil {
			return nil, fmt.Errorf("tool_result content: %w", err)
		}
		raw, _ := json.Marshal(text)
		out = append(out, wireMessage{
			Role:       "tool",
			Content:    raw,
			ToolCallID: tr.ToolUseID,
		})
	}

	if len(regular) > 0 {
		c, err := renderContent(regular)
		if err != nil {
			return nil, err
		}
		out = append(out, wireMessage{Role: "user", Content: c})
	}
	return out, nil
}

func renderAssistantMessage(content ir.Content) ([]wireMessage, error) {
	var texts []string
	var toolCalls []wireToolCall
	for _, b := range content {
		switch v := b.(type) {
		case *ir.TextBlock:
			texts = append(texts, v.Text)
		case *ir.ToolUseBlock:
			args, err := json.Marshal(v.Input)
			if err != nil {
				return nil, fmt.Errorf("tool_use input: %w", err)
			}
			toolCalls = append(toolCalls, wireToolCall{
				ID:   v.ID,
				Type: "function",
				Function: wireFunctionCall{
					Name:      v.Name,
					Arguments: string(args),
				},
			})
		case *ir.ThinkingBlock:
			// OpenAI o-series hides reasoning tokens server-side; nothing
			// to send back. Anthropic-style thinking blocks are dropped
			// for OpenAI. The capability middleware refuses requests
			// that require thinking against providers that don't declare
			// it, so this branch is only reached on degrade-opt-in.
		default:
			return nil, fmt.Errorf("openai: assistant content block %T not supported", b)
		}
	}

	msg := wireMessage{Role: "assistant"}
	if len(texts) > 0 {
		raw, _ := json.Marshal(strings.Join(texts, ""))
		msg.Content = raw
	} else {
		// OpenAI accepts null/empty content when only tool_calls are present.
		msg.Content = json.RawMessage("null")
	}
	if len(toolCalls) > 0 {
		msg.ToolCalls = toolCalls
	}
	return []wireMessage{msg}, nil
}

// renderContent emits the most idiomatic content form: a plain string
// when all blocks are text, or an array of typed parts otherwise.
func renderContent(content ir.Content) (json.RawMessage, error) {
	allText := true
	for _, b := range content {
		if _, ok := b.(*ir.TextBlock); !ok {
			allText = false
			break
		}
	}
	if allText {
		texts := make([]string, 0, len(content))
		for _, b := range content {
			texts = append(texts, b.(*ir.TextBlock).Text)
		}
		return json.Marshal(strings.Join(texts, ""))
	}
	// Mixed: emit OpenAI parts array using typed structs for stable field order.
	type wireImageURL struct {
		URL string `json:"url"`
	}
	type wirePart struct {
		Type     string        `json:"type"`
		Text     string        `json:"text,omitempty"`
		ImageURL *wireImageURL `json:"image_url,omitempty"`
	}
	parts := make([]wirePart, 0, len(content))
	for _, b := range content {
		switch v := b.(type) {
		case *ir.TextBlock:
			parts = append(parts, wirePart{Type: "text", Text: v.Text})
		case *ir.ImageBlock:
			url, err := imageURL(v)
			if err != nil {
				return nil, err
			}
			parts = append(parts, wirePart{Type: "image_url", ImageURL: &wireImageURL{URL: url}})
		default:
			return nil, fmt.Errorf("openai: user content block %T not supported", b)
		}
	}
	return json.Marshal(parts)
}

func imageURL(b *ir.ImageBlock) (string, error) {
	switch b.Source.Type {
	case "url":
		return b.Source.URL, nil
	case "base64":
		if b.Source.MediaType == "" {
			return "", fmt.Errorf("base64 image requires media_type")
		}
		return fmt.Sprintf("data:%s;base64,%s", b.Source.MediaType, b.Source.Data), nil
	}
	return "", fmt.Errorf("unknown image source type %q", b.Source.Type)
}

func concatTextBlocks(c ir.Content) (string, error) {
	var parts []string
	for _, b := range c {
		t, ok := b.(*ir.TextBlock)
		if !ok {
			return "", fmt.Errorf("only text blocks allowed; got %T", b)
		}
		parts = append(parts, t.Text)
	}
	return strings.Join(parts, "\n\n"), nil
}

func renderToolChoice(tc ir.ToolChoice) (json.RawMessage, error) {
	type wireFnRef struct {
		Name string `json:"name"`
	}
	type wireFnChoice struct {
		Type     string    `json:"type"`
		Function wireFnRef `json:"function"`
	}
	switch tc.Kind {
	case ir.ToolChoiceAuto:
		return json.RawMessage(`"auto"`), nil
	case ir.ToolChoiceAny:
		return json.RawMessage(`"required"`), nil
	case ir.ToolChoiceNone:
		return json.RawMessage(`"none"`), nil
	case ir.ToolChoiceTool:
		return json.Marshal(wireFnChoice{Type: "function", Function: wireFnRef{Name: tc.Name}})
	}
	return nil, fmt.Errorf("openai: unsupported tool_choice kind %q", tc.Kind)
}
