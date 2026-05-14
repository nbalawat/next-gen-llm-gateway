package openai

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// outResponse is the non-streaming /v1/chat/completions response.
type outResponse struct {
	ID      string      `json:"id"`
	Object  string      `json:"object"`
	Model   string      `json:"model"`
	Choices []outChoice `json:"choices"`
	Usage   *outUsage   `json:"usage,omitempty"`
}

type outChoice struct {
	Index        int        `json:"index"`
	Message      outMessage `json:"message"`
	FinishReason string     `json:"finish_reason"`
}

type outMessage struct {
	Role      string        `json:"role"`
	Content   any           `json:"content"`
	ToolCalls []outToolCall `json:"tool_calls,omitempty"`
}

type outToolCall struct {
	ID       string         `json:"id"`
	Type     string         `json:"type"`
	Function outFunctionCal `json:"function"`
}

type outFunctionCal struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type outUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// renderResponse emits an OpenAI Chat Completions JSON body from an IR
// Response. Text and tool_use blocks split into message.content and
// message.tool_calls.
func renderResponse(r *ir.Response) ([]byte, error) {
	var texts []string
	var toolCalls []outToolCall
	for _, b := range r.Content {
		switch v := b.(type) {
		case *ir.TextBlock:
			texts = append(texts, v.Text)
		case *ir.ToolUseBlock:
			args, err := json.Marshal(v.Input)
			if err != nil {
				return nil, fmt.Errorf("tool_use args: %w", err)
			}
			toolCalls = append(toolCalls, outToolCall{
				ID:       v.ID,
				Type:     "function",
				Function: outFunctionCal{Name: v.Name, Arguments: string(args)},
			})
		case *ir.ThinkingBlock:
			// OpenAI does not expose thinking text in chat completions.
			// Drop silently; the capability middleware already enforces
			// upstream that thinking can only be requested against
			// providers that declare it.
		}
	}
	msg := outMessage{Role: string(r.Role)}
	if len(texts) == 0 && len(toolCalls) > 0 {
		msg.Content = nil
	} else {
		msg.Content = strings.Join(texts, "")
	}
	if len(toolCalls) > 0 {
		msg.ToolCalls = toolCalls
	}
	w := outResponse{
		ID:     r.ID,
		Object: "chat.completion",
		Model:  r.Model,
		Choices: []outChoice{{
			Index:        0,
			Message:      msg,
			FinishReason: stopReasonToFinish(r.StopReason),
		}},
	}
	if r.Usage != nil {
		w.Usage = &outUsage{
			PromptTokens:     r.Usage.InputTokens,
			CompletionTokens: r.Usage.OutputTokens,
			TotalTokens:      r.Usage.InputTokens + r.Usage.OutputTokens,
		}
	}
	return json.Marshal(w)
}

// streamEgress projects IR events back into OpenAI SSE chunks.
// The state machine is the inverse of internal/llm/adapters/openai.projectStream.
type streamEgress struct {
	w          io.Writer
	flusher    func()
	id         string
	model      string
	nextOAIIdx int
	irToOAI    map[int]int
	// activeText: did we already emit the first text chunk for this block?
	textOpened bool
}

func newStreamEgress(w io.Writer, flusher func()) *streamEgress {
	return &streamEgress{w: w, flusher: flusher, irToOAI: map[int]int{}}
}

// chunk is the wire shape of one /v1/chat/completions stream chunk.
type chunk struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Model   string        `json:"model"`
	Choices []chunkChoice `json:"choices"`
	Usage   *outUsage     `json:"usage,omitempty"`
}

type chunkChoice struct {
	Index        int           `json:"index"`
	Delta        chunkDelta    `json:"delta"`
	FinishReason *string       `json:"finish_reason"`
}

type chunkDelta struct {
	Role      string                `json:"role,omitempty"`
	Content   *string               `json:"content,omitempty"`
	ToolCalls []chunkToolCallDelta  `json:"tool_calls,omitempty"`
}

type chunkToolCallDelta struct {
	Index    int                    `json:"index"`
	ID       string                 `json:"id,omitempty"`
	Type     string                 `json:"type,omitempty"`
	Function chunkFunctionCallDelta `json:"function"`
}

type chunkFunctionCallDelta struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

func (e *streamEgress) writeChunk(c chunk) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(e.w, "data: %s\n\n", b); err != nil {
		return err
	}
	if e.flusher != nil {
		e.flusher()
	}
	return nil
}

func (e *streamEgress) writeDone() {
	_, _ = io.WriteString(e.w, "data: [DONE]\n\n")
	if e.flusher != nil {
		e.flusher()
	}
}

func (e *streamEgress) project(ev ir.Event) error {
	switch v := ev.(type) {
	case *ir.MessageStartEvt:
		e.id = v.Message.ID
		e.model = v.Message.Model
		role := "assistant"
		return e.writeChunk(chunk{
			ID:     e.id, Object: "chat.completion.chunk", Model: e.model,
			Choices: []chunkChoice{{Index: 0, Delta: chunkDelta{Role: role}}},
		})
	case *ir.BlockStartEvt:
		switch b := v.ContentBlock.(type) {
		case *ir.TextBlock:
			e.textOpened = true
			// OpenAI doesn't have a block_start chunk for text; the first
			// content delta is enough. Emit nothing.
			return nil
		case *ir.ToolUseBlock:
			oaiIdx := e.nextOAIIdx
			e.nextOAIIdx++
			e.irToOAI[v.Index] = oaiIdx
			return e.writeChunk(chunk{
				ID: e.id, Object: "chat.completion.chunk", Model: e.model,
				Choices: []chunkChoice{{
					Index: 0,
					Delta: chunkDelta{ToolCalls: []chunkToolCallDelta{{
						Index:    oaiIdx,
						ID:       b.ID,
						Type:     "function",
						Function: chunkFunctionCallDelta{Name: b.Name, Arguments: ""},
					}}},
				}},
			})
		case *ir.ThinkingBlock:
			// Hidden from OpenAI clients.
			return nil
		}
	case *ir.BlockDeltaEvt:
		switch d := v.Delta.(type) {
		case *ir.TextDelta:
			s := d.Text
			return e.writeChunk(chunk{
				ID: e.id, Object: "chat.completion.chunk", Model: e.model,
				Choices: []chunkChoice{{
					Index: 0,
					Delta: chunkDelta{Content: &s},
				}},
			})
		case *ir.InputJSONDelta:
			oaiIdx, ok := e.irToOAI[v.Index]
			if !ok {
				return fmt.Errorf("openai egress: input_json_delta for unknown IR block %d", v.Index)
			}
			return e.writeChunk(chunk{
				ID: e.id, Object: "chat.completion.chunk", Model: e.model,
				Choices: []chunkChoice{{
					Index: 0,
					Delta: chunkDelta{ToolCalls: []chunkToolCallDelta{{
						Index:    oaiIdx,
						Function: chunkFunctionCallDelta{Arguments: d.PartialJSON},
					}}},
				}},
			})
		case *ir.ThinkingDelta, *ir.SignatureDelta:
			return nil
		}
	case *ir.BlockStopEvt:
		// OpenAI stream has no explicit block_stop; nothing to emit.
		return nil
	case *ir.MessageDeltaEvt:
		if v.StopReason != "" {
			fr := stopReasonToFinish(v.StopReason)
			return e.writeChunk(chunk{
				ID: e.id, Object: "chat.completion.chunk", Model: e.model,
				Choices: []chunkChoice{{Index: 0, Delta: chunkDelta{}, FinishReason: &fr}},
			})
		}
		if v.Usage != nil {
			u := &outUsage{
				PromptTokens:     v.Usage.InputTokens,
				CompletionTokens: v.Usage.OutputTokens,
				TotalTokens:      v.Usage.InputTokens + v.Usage.OutputTokens,
			}
			return e.writeChunk(chunk{
				ID: e.id, Object: "chat.completion.chunk", Model: e.model,
				Choices: []chunkChoice{}, Usage: u,
			})
		}
		return nil
	case *ir.MessageStopEvt:
		e.writeDone()
		return nil
	case *ir.PingEvt:
		// OpenAI streams don't have an explicit ping; drop.
		return nil
	case *ir.ErrorEvt:
		// Emit an SSE comment + a final chunk with an error-style finish.
		// OpenAI does not have a canonical mid-stream error frame; the
		// most compatible behavior is to write a JSON error frame and
		// terminate. We mark the SSE event as "error" so downstream
		// proxies that respect event names can react.
		body, _ := json.Marshal(map[string]any{
			"error": map[string]any{"type": v.Code, "message": v.Message},
		})
		_, _ = fmt.Fprintf(e.w, "event: error\ndata: %s\n\n", body)
		if e.flusher != nil {
			e.flusher()
		}
		return nil
	}
	return nil
}

// stopReasonToFinish maps the IR's Anthropic-style stop reasons back to
// OpenAI's finish_reason vocabulary.
func stopReasonToFinish(s string) string {
	switch s {
	case "end_turn":
		return "stop"
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "content_filter":
		return "content_filter"
	case "":
		return ""
	}
	return s
}
