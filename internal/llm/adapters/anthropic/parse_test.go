package anthropic

import (
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

func TestParseResponse_Basic(t *testing.T) {
	body := []byte(`{
		"id":"msg_01ABC",
		"type":"message",
		"role":"assistant",
		"model":"claude-opus-4-7",
		"content":[
			{"type":"text","text":"Hello!"}
		],
		"stop_reason":"end_turn",
		"usage":{"input_tokens":5,"output_tokens":2}
	}`)
	resp, err := parseResponse(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if resp.ID != "msg_01ABC" || resp.Model != "claude-opus-4-7" {
		t.Errorf("metadata lost: %+v", resp)
	}
	if resp.Role != ir.RoleAssistant {
		t.Errorf("role: %q", resp.Role)
	}
	if len(resp.Content) != 1 {
		t.Fatalf("content count: %d", len(resp.Content))
	}
	tb, ok := resp.Content[0].(*ir.TextBlock)
	if !ok || tb.Text != "Hello!" {
		t.Errorf("text block: %#v", resp.Content[0])
	}
	if resp.Usage == nil || resp.Usage.InputTokens != 5 || resp.Usage.OutputTokens != 2 {
		t.Errorf("usage: %+v", resp.Usage)
	}
}

func TestParseResponse_ToolUseBlock(t *testing.T) {
	body := []byte(`{
		"id":"msg_01XYZ",
		"type":"message",
		"role":"assistant",
		"model":"claude-opus-4-7",
		"content":[
			{"type":"text","text":"Let me check the weather."},
			{"type":"tool_use","id":"toolu_01","name":"get_weather","input":{"location":"SF"}}
		],
		"stop_reason":"tool_use",
		"usage":{"input_tokens":12,"output_tokens":18}
	}`)
	resp, err := parseResponse(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(resp.Content) != 2 {
		t.Fatalf("content count: %d", len(resp.Content))
	}
	tu, ok := resp.Content[1].(*ir.ToolUseBlock)
	if !ok {
		t.Fatalf("expected tool_use, got %T", resp.Content[1])
	}
	if tu.Name != "get_weather" {
		t.Errorf("tool name: %q", tu.Name)
	}
	if tu.Input["location"] != "SF" {
		t.Errorf("tool input: %#v", tu.Input)
	}
}

func TestParseStreamEvent_AllTypes(t *testing.T) {
	cases := []struct {
		name string
		data string
		kind ir.EventKind
	}{
		{
			"message_start",
			`{"type":"message_start","message":{"id":"msg_X","model":"m","role":"assistant","content":[],"usage":{"input_tokens":3,"output_tokens":0}}}`,
			ir.EventMessageStart,
		},
		{
			"content_block_start_text",
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			ir.EventBlockStart,
		},
		{
			"content_block_delta_text",
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}`,
			ir.EventBlockDelta,
		},
		{
			"content_block_delta_input_json",
			`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"x\":"}}`,
			ir.EventBlockDelta,
		},
		{
			"content_block_stop",
			`{"type":"content_block_stop","index":0}`,
			ir.EventBlockStop,
		},
		{
			"message_delta",
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`,
			ir.EventMessageDelta,
		},
		{
			"message_stop",
			`{"type":"message_stop"}`,
			ir.EventMessageStop,
		},
		{
			"ping",
			`{"type":"ping"}`,
			ir.EventPing,
		},
		{
			"error",
			`{"type":"error","error":{"type":"overloaded_error","message":"too busy"}}`,
			ir.EventError,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ev, err := parseStreamEvent([]byte(c.data))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if ev.EventKind() != c.kind {
				t.Fatalf("kind: got %q, want %q", ev.EventKind(), c.kind)
			}
		})
	}
}

func TestParseStreamEvent_UnknownTypeRejected(t *testing.T) {
	_, err := parseStreamEvent([]byte(`{"type":"made_up_event"}`))
	if err == nil {
		t.Fatal("expected error on unknown event type")
	}
}
