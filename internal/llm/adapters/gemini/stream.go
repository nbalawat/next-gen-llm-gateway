package gemini

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// streamChunk is the structure of a streamGenerateContent SSE frame.
// We request ?alt=sse so the upstream emits text/event-stream rather
// than chunked JSON arrays.
type streamChunk struct {
	Candidates    []streamCandidate `json:"candidates"`
	UsageMetadata *wireUsageMeta    `json:"usageMetadata,omitempty"`
	ModelVersion  string            `json:"modelVersion,omitempty"`
}

type streamCandidate struct {
	Content      wireContent `json:"content"`
	FinishReason string      `json:"finishReason,omitempty"`
	Index        int         `json:"index,omitempty"`
}

// projectStream consumes Gemini's SSE stream and projects to IR events.
// Each Gemini chunk may contain incremental text, a function call, or
// only metadata (finish/usage). The projector maintains per-block-type
// state much like the OpenAI projector but the discrimination key is
// per-part-kind rather than per-tool-call-index.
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

	var dataBuf strings.Builder
	flushFrame := func() bool {
		data := strings.TrimSpace(dataBuf.String())
		dataBuf.Reset()
		if data == "" {
			return true
		}
		var chunk streamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			_ = emit(&ir.ErrorEvt{Code: "parse_error", Message: err.Error()})
			return false
		}
		return st.consume(&chunk, emit)
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if !flushFrame() {
				return
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataBuf.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	flushFrame()
	if err := scanner.Err(); err != nil {
		_ = emit(&ir.ErrorEvt{Code: "read_error", Message: err.Error()})
		return
	}
	st.flushStop(emit)
}

type projState struct {
	started     bool
	textOpenIdx int  // IR index of text block currently open, or -1
	nextIRIdx   int
	usage       *ir.Usage
	model       string
	stopEmitted bool
}

func newProjState() *projState {
	return &projState{textOpenIdx: -1}
}

func (s *projState) emitMessageStart(chunk *streamChunk, emit func(ir.Event) bool) bool {
	if s.started {
		return true
	}
	s.started = true
	model := s.model
	if chunk != nil && chunk.ModelVersion != "" {
		model = chunk.ModelVersion
		s.model = model
	}
	return emit(&ir.MessageStartEvt{Message: ir.Response{
		ID:    "",
		Model: model,
		Role:  ir.RoleAssistant,
	}})
}

func (s *projState) consume(chunk *streamChunk, emit func(ir.Event) bool) bool {
	if !s.emitMessageStart(chunk, emit) {
		return false
	}
	if chunk.UsageMetadata != nil {
		s.usage = &ir.Usage{
			InputTokens:          chunk.UsageMetadata.PromptTokenCount,
			OutputTokens:         chunk.UsageMetadata.CandidatesTokenCount,
			CacheReadInputTokens: chunk.UsageMetadata.CachedContentTokenCount,
		}
	}
	if len(chunk.Candidates) == 0 {
		return true
	}
	cand := chunk.Candidates[0]
	for _, p := range cand.Content.Parts {
		switch {
		case p.Text != "":
			if s.textOpenIdx < 0 {
				s.textOpenIdx = s.nextIRIdx
				s.nextIRIdx++
				if !emit(&ir.BlockStartEvt{Index: s.textOpenIdx, ContentBlock: &ir.TextBlock{Text: ""}}) {
					return false
				}
			}
			if !emit(&ir.BlockDeltaEvt{Index: s.textOpenIdx, Delta: &ir.TextDelta{Text: p.Text}}) {
				return false
			}
		case p.FunctionCall != nil:
			if s.textOpenIdx >= 0 {
				if !emit(&ir.BlockStopEvt{Index: s.textOpenIdx}) {
					return false
				}
				s.textOpenIdx = -1
			}
			idx := s.nextIRIdx
			s.nextIRIdx++
			if !emit(&ir.BlockStartEvt{
				Index: idx,
				ContentBlock: &ir.ToolUseBlock{
					ID:    "gemfn_" + p.FunctionCall.Name,
					Name:  p.FunctionCall.Name,
					Input: map[string]any{},
				},
			}) {
				return false
			}
			// Gemini delivers the complete args in one frame; serialize
			// to JSON and emit as a single input_json_delta, then close.
			args, _ := json.Marshal(p.FunctionCall.Args)
			if !emit(&ir.BlockDeltaEvt{Index: idx, Delta: &ir.InputJSONDelta{PartialJSON: string(args)}}) {
				return false
			}
			if !emit(&ir.BlockStopEvt{Index: idx}) {
				return false
			}
		}
	}
	if cand.FinishReason != "" {
		if s.textOpenIdx >= 0 {
			if !emit(&ir.BlockStopEvt{Index: s.textOpenIdx}) {
				return false
			}
			s.textOpenIdx = -1
		}
		s.stopEmitted = true
		if !emit(&ir.MessageDeltaEvt{StopReason: mapFinishReason(cand.FinishReason)}) {
			return false
		}
	}
	return true
}

func (s *projState) flushStop(emit func(ir.Event) bool) {
	if !s.started {
		return
	}
	if s.textOpenIdx >= 0 {
		_ = emit(&ir.BlockStopEvt{Index: s.textOpenIdx})
	}
	if !s.stopEmitted {
		_ = emit(&ir.MessageDeltaEvt{StopReason: ""})
	}
	if s.usage != nil {
		_ = emit(&ir.MessageDeltaEvt{Usage: s.usage})
	}
	_ = emit(&ir.MessageStopEvt{})
}
