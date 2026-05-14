package openai

import (
	"context"
	"strings"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// runStream drives projectStream against a fixture string and returns
// the IR events it emits.
func runStream(t *testing.T, sse string) []ir.Event {
	t.Helper()
	ctx := context.Background()
	out := make(chan ir.Event, 64)
	done := make(chan struct{})
	go func() {
		projectStream(ctx, strings.NewReader(sse), out)
		close(out)
		close(done)
	}()
	var events []ir.Event
	for ev := range out {
		events = append(events, ev)
	}
	<-done
	return events
}

func TestProjectStream_TextOnly(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"id":"X","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"id":"X","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}`,
		`data: {"id":"X","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}`,
		`data: {"id":"X","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`data: {"id":"X","object":"chat.completion.chunk","model":"gpt-4o","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	events := runStream(t, sse)

	wantKinds := []ir.EventKind{
		ir.EventMessageStart,
		ir.EventBlockStart,
		ir.EventBlockDelta, ir.EventBlockDelta,
		ir.EventBlockStop,
		ir.EventMessageDelta, // stop reason
		ir.EventMessageDelta, // usage
		ir.EventMessageStop,
	}
	if len(events) != len(wantKinds) {
		var got []ir.EventKind
		for _, e := range events {
			got = append(got, e.EventKind())
		}
		t.Fatalf("got %v, want %v", got, wantKinds)
	}
	for i, w := range wantKinds {
		if events[i].EventKind() != w {
			t.Errorf("event %d: got %q, want %q", i, events[i].EventKind(), w)
		}
	}

	// Reassemble text from deltas.
	var text strings.Builder
	for _, e := range events {
		if d, ok := e.(*ir.BlockDeltaEvt); ok {
			if td, ok := d.Delta.(*ir.TextDelta); ok {
				text.WriteString(td.Text)
			}
		}
	}
	if text.String() != "Hello" {
		t.Errorf("text: %q", text.String())
	}
}

func TestProjectStream_ToolCallAssembly(t *testing.T) {
	// OpenAI streams the function name in the first tool_calls delta
	// and arguments in subsequent ones.
	sse := strings.Join([]string{
		`data: {"id":"X","model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"id":"X","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"X","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"loc"}}]},"finish_reason":null}]}`,
		`data: {"id":"X","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\":\"SF\"}"}}]},"finish_reason":null}]}`,
		`data: {"id":"X","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")
	events := runStream(t, sse)

	// Find the tool_use block_start and the input_json deltas.
	var sawToolUse bool
	var partials []string
	for _, e := range events {
		if bs, ok := e.(*ir.BlockStartEvt); ok {
			if tu, ok := bs.ContentBlock.(*ir.ToolUseBlock); ok {
				sawToolUse = true
				if tu.Name != "get_weather" || tu.ID != "call_1" {
					t.Errorf("tool_use seeded: %+v", tu)
				}
			}
		}
		if d, ok := e.(*ir.BlockDeltaEvt); ok {
			if jd, ok := d.Delta.(*ir.InputJSONDelta); ok {
				partials = append(partials, jd.PartialJSON)
			}
		}
	}
	if !sawToolUse {
		t.Fatal("expected a tool_use block_start")
	}
	got := strings.Join(partials, "")
	if got != `{"loc":"SF"}` {
		t.Errorf("reassembled args: %q", got)
	}
}

func TestProjectStream_TextThenToolClosesTextBlockFirst(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"id":"X","model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"id":"X","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"thinking..."},"finish_reason":null}]}`,
		`data: {"id":"X","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c","type":"function","function":{"name":"f","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"X","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")
	events := runStream(t, sse)

	// Sequence must include: BlockStop(text) before BlockStart(tool_use).
	var idxStopText, idxStartTool int = -1, -1
	for i, e := range events {
		if _, ok := e.(*ir.BlockStopEvt); ok && idxStopText < 0 {
			idxStopText = i
		}
		if bs, ok := e.(*ir.BlockStartEvt); ok {
			if _, ok := bs.ContentBlock.(*ir.ToolUseBlock); ok {
				idxStartTool = i
				break
			}
		}
	}
	if idxStopText < 0 || idxStartTool < 0 {
		t.Fatalf("missing events; got %d events", len(events))
	}
	if idxStopText >= idxStartTool {
		t.Errorf("BlockStop(text) at %d should precede BlockStart(tool_use) at %d", idxStopText, idxStartTool)
	}
}

func TestProjectStream_HandlesEmptyStream(t *testing.T) {
	events := runStream(t, "data: [DONE]\n\n")
	// No message_start was needed since no chunks arrived.
	for _, e := range events {
		if e.EventKind() == ir.EventMessageStart {
			t.Errorf("unexpected message_start in empty stream")
		}
	}
}
