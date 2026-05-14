package openai

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

func TestRenderRequest_SystemBecomesLeadingMessage(t *testing.T) {
	body, err := renderRequest(&ir.Request{
		Model:    "gpt-4o",
		System:   ir.Content{&ir.TextBlock{Text: "be brief"}},
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	}, false)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	var got struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		}
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got.Messages) != 2 {
		t.Fatalf("messages: %d", len(got.Messages))
	}
	if got.Messages[0].Role != "system" || got.Messages[0].Content != "be brief" {
		t.Errorf("system msg: %+v", got.Messages[0])
	}
	if got.Messages[1].Role != "user" || got.Messages[1].Content != "hi" {
		t.Errorf("user msg: %+v", got.Messages[1])
	}
}

func TestRenderRequest_ImagePartArray(t *testing.T) {
	body, err := renderRequest(&ir.Request{
		Model: "gpt-4o",
		Messages: ir.Messages{{
			Role: ir.RoleUser,
			Content: ir.Content{
				&ir.TextBlock{Text: "What's this?"},
				&ir.ImageBlock{Source: ir.ImageSource{Type: "url", URL: "https://x/y.png"}},
			},
		}},
	}, false)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	// content must be an array.
	if !strings.Contains(string(body), `"image_url":{"url":"https://x/y.png"}`) {
		t.Errorf("image_url missing:\n%s", body)
	}
	if !strings.Contains(string(body), `"type":"text","text":"What's this?"`) {
		t.Errorf("text part missing:\n%s", body)
	}
}

func TestRenderRequest_ToolUseInAssistant(t *testing.T) {
	body, err := renderRequest(&ir.Request{
		Model: "gpt-4o",
		Messages: ir.Messages{
			ir.SimpleTextMessage(ir.RoleUser, "weather?"),
			{Role: ir.RoleAssistant, Content: ir.Content{
				&ir.ToolUseBlock{ID: "call_1", Name: "get_weather", Input: map[string]any{"loc": "SF"}},
			}},
		},
	}, false)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(string(body), `"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"loc\":\"SF\"}"}}]`) {
		t.Errorf("tool_calls missing:\n%s", body)
	}
}

func TestRenderRequest_ToolResultSplitToToolRole(t *testing.T) {
	body, err := renderRequest(&ir.Request{
		Model: "gpt-4o",
		Messages: ir.Messages{
			ir.SimpleTextMessage(ir.RoleUser, "hi"),
			{Role: ir.RoleAssistant, Content: ir.Content{
				&ir.ToolUseBlock{ID: "call_1", Name: "lookup", Input: map[string]any{}},
			}},
			{Role: ir.RoleUser, Content: ir.Content{
				&ir.ToolResultBlock{ToolUseID: "call_1", Content: ir.Content{&ir.TextBlock{Text: "result"}}},
				&ir.TextBlock{Text: "what now?"},
			}},
		},
	}, false)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(string(body), `"role":"tool","content":"result","tool_call_id":"call_1"`) {
		t.Errorf("tool role message missing:\n%s", body)
	}
	// Plus the trailing user prompt.
	if !strings.Contains(string(body), `"role":"user","content":"what now?"`) {
		t.Errorf("user follow-up missing:\n%s", body)
	}
}

func TestRenderRequest_ToolChoiceShapes(t *testing.T) {
	cases := []struct {
		k    ir.ToolChoiceKind
		name string
		want string
	}{
		{ir.ToolChoiceAuto, "", `"auto"`},
		{ir.ToolChoiceAny, "", `"required"`},
		{ir.ToolChoiceNone, "", `"none"`},
		{ir.ToolChoiceTool, "lookup", `{"type":"function","function":{"name":"lookup"}}`},
	}
	for _, c := range cases {
		tc := ir.ToolChoice{Kind: c.k, Name: c.name}
		body, err := renderRequest(&ir.Request{
			Model:      "gpt-4o",
			Messages:   ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
			ToolChoice: &tc,
		}, false)
		if err != nil {
			t.Fatalf("render %v: %v", c.k, err)
		}
		var probe struct {
			ToolChoice json.RawMessage `json:"tool_choice"`
		}
		_ = json.Unmarshal(body, &probe)
		if string(probe.ToolChoice) != c.want {
			t.Errorf("kind %q: got %s, want %s", c.k, probe.ToolChoice, c.want)
		}
	}
}

func TestRenderRequest_StreamOptions(t *testing.T) {
	body, _ := renderRequest(&ir.Request{
		Model:    "gpt-4o",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
	}, true)
	if !strings.Contains(string(body), `"stream":true`) {
		t.Errorf("stream not set:\n%s", body)
	}
	if !strings.Contains(string(body), `"stream_options":{"include_usage":true}`) {
		t.Errorf("stream_options not set:\n%s", body)
	}
}

func TestRenderRequest_ExtensionsForwarded(t *testing.T) {
	seed := int64(42)
	body, _ := renderRequest(&ir.Request{
		Model:    "o3",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
		Ext: ir.ProviderExtensions{OpenAI: &ir.OpenAIExt{
			ReasoningEffort: "high",
			Seed:            &seed,
		}},
	}, false)
	if !strings.Contains(string(body), `"reasoning_effort":"high"`) {
		t.Errorf("reasoning_effort missing:\n%s", body)
	}
	if !strings.Contains(string(body), `"seed":42`) {
		t.Errorf("seed missing:\n%s", body)
	}
}
