package openai

import (
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

func TestParseResponse_TextOnly(t *testing.T) {
	body := []byte(`{
		"id":"chatcmpl-X","object":"chat.completion","model":"gpt-4o",
		"choices":[{
			"index":0,
			"message":{"role":"assistant","content":"Hello!"},
			"finish_reason":"stop"
		}],
		"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}
	}`)
	resp, err := parseResponse(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if resp.ID != "chatcmpl-X" {
		t.Errorf("id: %q", resp.ID)
	}
	if resp.StopReason != "end_turn" {
		t.Errorf("stop_reason: %q (raw stop -> end_turn)", resp.StopReason)
	}
	if len(resp.Content) != 1 {
		t.Fatalf("content: %v", resp.Content)
	}
	tb, ok := resp.Content[0].(*ir.TextBlock)
	if !ok || tb.Text != "Hello!" {
		t.Errorf("text: %#v", resp.Content[0])
	}
	if resp.Usage == nil || resp.Usage.InputTokens != 5 || resp.Usage.OutputTokens != 2 {
		t.Errorf("usage: %+v", resp.Usage)
	}
}

func TestParseResponse_WithToolCalls(t *testing.T) {
	body := []byte(`{
		"id":"chatcmpl-X","object":"chat.completion","model":"gpt-4o",
		"choices":[{
			"index":0,
			"message":{
				"role":"assistant",
				"content":null,
				"tool_calls":[{
					"id":"call_1","type":"function",
					"function":{"name":"get_weather","arguments":"{\"loc\":\"SF\"}"}
				}]
			},
			"finish_reason":"tool_calls"
		}]
	}`)
	resp, err := parseResponse(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if resp.StopReason != "tool_use" {
		t.Errorf("stop_reason: %q", resp.StopReason)
	}
	if len(resp.Content) != 1 {
		t.Fatalf("content: %v", resp.Content)
	}
	tu, ok := resp.Content[0].(*ir.ToolUseBlock)
	if !ok {
		t.Fatalf("expected tool_use, got %T", resp.Content[0])
	}
	if tu.Name != "get_weather" || tu.ID != "call_1" || tu.Input["loc"] != "SF" {
		t.Errorf("tool_use: %+v", tu)
	}
}

func TestParseResponse_FinishReasonsAllMap(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"stop", "end_turn"},
		{"length", "max_tokens"},
		{"tool_calls", "tool_use"},
		{"function_call", "tool_use"},
		{"content_filter", "content_filter"},
	}
	for _, c := range cases {
		got := mapFinishReason(c.raw)
		if got != c.want {
			t.Errorf("%q -> %q, want %q", c.raw, got, c.want)
		}
	}
}
