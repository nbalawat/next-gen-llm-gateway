package openai

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// streamChunk is the per-frame payload of OpenAI's chat completion stream.
type streamChunk struct {
	ID      string            `json:"id"`
	Object  string            `json:"object"`
	Model   string            `json:"model"`
	Choices []streamChoice    `json:"choices"`
	Usage   *wireUsage        `json:"usage,omitempty"`
}

type streamChoice struct {
	Index        int          `json:"index"`
	Delta        streamDelta  `json:"delta"`
	FinishReason *string      `json:"finish_reason"`
}

type streamDelta struct {
	Role      string             `json:"role,omitempty"`
	Content   *string            `json:"content,omitempty"`
	ToolCalls []streamToolCall   `json:"tool_calls,omitempty"`
}

type streamToolCall struct {
	Index    int                  `json:"index"`
	ID       string               `json:"id,omitempty"`
	Type     string               `json:"type,omitempty"`
	Function streamFunctionCall   `json:"function"`
}

type streamFunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// projectStream drives a state machine that translates the OpenAI SSE
// stream into the IR event stream, synthesizing block boundaries which
// OpenAI does not emit.
func projectStream(ctx context.Context, body io.Reader, out chan<- ir.Event) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	st := newProjState()
	emit := func(ev ir.Event) bool {
		select {
		case <-ctx.Done():
			return false
		case out <- ev:
			return true
		}
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" || strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var chunk streamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			_ = emit(&ir.ErrorEvt{Code: "parse_error", Message: err.Error()})
			return
		}
		if err := st.consume(&chunk, emit); err != nil {
			_ = emit(&ir.ErrorEvt{Code: "stream_error", Message: err.Error()})
			return
		}
		if st.aborted {
			return
		}
	}
	if err := scanner.Err(); err != nil {
		_ = emit(&ir.ErrorEvt{Code: "read_error", Message: err.Error()})
		return
	}
	st.flushStop(emit)
}

// projState holds the streaming projector's accumulator. It maps the
// monotonically-increasing OpenAI "tool_calls[i].index" namespace into
// the IR's block-index namespace, opening/closing blocks as the OpenAI
// stream interleaves content and tool calls.
type projState struct {
	startedMessage bool
	openTextIdx    int  // IR index of the open text block, -1 if none
	toolOAItoIR    map[int]int
	nextIRIdx      int  // next free IR block index
	stopReason     string
	usage          *ir.Usage
	aborted        bool
}

func newProjState() *projState {
	return &projState{
		openTextIdx: -1,
		toolOAItoIR: make(map[int]int),
	}
}

func (s *projState) emitMessageStart(chunk *streamChunk, emit func(ir.Event) bool) bool {
	if s.startedMessage {
		return true
	}
	s.startedMessage = true
	return emit(&ir.MessageStartEvt{Message: ir.Response{
		ID:    chunk.ID,
		Model: chunk.Model,
		Role:  ir.RoleAssistant,
	}})
}

func (s *projState) consume(chunk *streamChunk, emit func(ir.Event) bool) error {
	if !s.emitMessageStart(chunk, emit) {
		s.aborted = true
		return nil
	}

	if len(chunk.Choices) == 0 && chunk.Usage != nil {
		// Trailing usage frame (only when stream_options.include_usage=true).
		s.usage = &ir.Usage{
			InputTokens:  chunk.Usage.PromptTokens,
			OutputTokens: chunk.Usage.CompletionTokens,
		}
		return nil
	}
	if len(chunk.Choices) == 0 {
		return nil
	}
	choice := chunk.Choices[0]
	d := choice.Delta

	// Text content delta.
	if d.Content != nil && *d.Content != "" {
		if s.openTextIdx < 0 {
			s.openTextIdx = s.nextIRIdx
			s.nextIRIdx++
			if !emit(&ir.BlockStartEvt{
				Index:        s.openTextIdx,
				ContentBlock: &ir.TextBlock{Text: ""},
			}) {
				s.aborted = true
				return nil
			}
		}
		if !emit(&ir.BlockDeltaEvt{
			Index: s.openTextIdx,
			Delta: &ir.TextDelta{Text: *d.Content},
		}) {
			s.aborted = true
			return nil
		}
	}

	// Tool-call deltas. Each oai tool_call index maps to a distinct
	// IR block. The first sighting opens the block; subsequent ones
	// stream input_json_delta.
	for _, tc := range d.ToolCalls {
		irIdx, ok := s.toolOAItoIR[tc.Index]
		if !ok {
			// Close any open text block before opening a tool block —
			// IR blocks are non-overlapping by convention.
			if s.openTextIdx >= 0 {
				if !emit(&ir.BlockStopEvt{Index: s.openTextIdx}) {
					s.aborted = true
					return nil
				}
				s.openTextIdx = -1
			}
			irIdx = s.nextIRIdx
			s.nextIRIdx++
			s.toolOAItoIR[tc.Index] = irIdx
			if !emit(&ir.BlockStartEvt{
				Index: irIdx,
				ContentBlock: &ir.ToolUseBlock{
					ID:    tc.ID,
					Name:  tc.Function.Name,
					Input: map[string]any{},
				},
			}) {
				s.aborted = true
				return nil
			}
		}
		if tc.Function.Arguments != "" {
			if !emit(&ir.BlockDeltaEvt{
				Index: irIdx,
				Delta: &ir.InputJSONDelta{PartialJSON: tc.Function.Arguments},
			}) {
				s.aborted = true
				return nil
			}
		}
	}

	if choice.FinishReason != nil && *choice.FinishReason != "" {
		s.stopReason = mapFinishReason(*choice.FinishReason)
		// Close any blocks that are still open.
		s.closeOpenBlocks(emit)
		// message_delta carrying the stop reason; usage may arrive in a
		// later chunk and we'll send a second message_delta then.
		if !emit(&ir.MessageDeltaEvt{StopReason: s.stopReason}) {
			s.aborted = true
			return nil
		}
	}
	return nil
}

func (s *projState) closeOpenBlocks(emit func(ir.Event) bool) {
	if s.openTextIdx >= 0 {
		_ = emit(&ir.BlockStopEvt{Index: s.openTextIdx})
		s.openTextIdx = -1
	}
	for _, irIdx := range s.toolOAItoIR {
		_ = emit(&ir.BlockStopEvt{Index: irIdx})
	}
	s.toolOAItoIR = map[int]int{}
}

func (s *projState) flushStop(emit func(ir.Event) bool) {
	if s.aborted {
		return
	}
	// Defensive: if the server hung up before finish_reason, close blocks.
	s.closeOpenBlocks(emit)
	if s.usage != nil {
		_ = emit(&ir.MessageDeltaEvt{Usage: s.usage})
	}
	_ = emit(&ir.MessageStopEvt{})
}
