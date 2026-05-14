package anthropic

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

func TestRenderRequest_BasicShape(t *testing.T) {
	maxTok := 256
	temp := 0.5
	req := &ir.Request{
		Model:     "claude-opus-4-7",
		System:    ir.Content{&ir.TextBlock{Text: "You are helpful."}},
		Messages:  ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "Hi")},
		MaxTokens: &maxTok,
		Temperature: &temp,
	}
	body, err := renderRequest(req, false)
	if err != nil {
		t.Fatalf("render: %v", err)
	}

	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("rendered body not JSON: %v", err)
	}
	if got["model"] != "claude-opus-4-7" {
		t.Errorf("model: %v", got["model"])
	}
	if got["max_tokens"].(float64) != 256 {
		t.Errorf("max_tokens: %v", got["max_tokens"])
	}
	if got["temperature"].(float64) != 0.5 {
		t.Errorf("temperature: %v", got["temperature"])
	}
	if got["stream"] != nil && got["stream"] != false {
		t.Errorf("stream should be omitted when false, got %v", got["stream"])
	}

	// system was passed as Content blocks: must remain a typed array.
	sys, ok := got["system"].([]any)
	if !ok {
		t.Fatalf("system should be an array, got %T", got["system"])
	}
	if len(sys) != 1 {
		t.Fatalf("system blocks: %d", len(sys))
	}
	sb := sys[0].(map[string]any)
	if sb["type"] != "text" || sb["text"] != "You are helpful." {
		t.Errorf("system block shape: %#v", sb)
	}

	// messages[0].content was a single text block.
	msgs, ok := got["messages"].([]any)
	if !ok || len(msgs) != 1 {
		t.Fatalf("messages: %#v", got["messages"])
	}
}

func TestRenderRequest_DefaultMaxTokens(t *testing.T) {
	body, err := renderRequest(&ir.Request{
		Model:    "claude-opus-4-7",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "Hi")},
	}, false)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	var got map[string]any
	_ = json.Unmarshal(body, &got)
	if got["max_tokens"].(float64) != 1024 {
		t.Errorf("default max_tokens lost: %v", got["max_tokens"])
	}
}

func TestRenderRequest_RejectsEmpty(t *testing.T) {
	if _, err := renderRequest(&ir.Request{}, false); err == nil {
		t.Error("expected error for missing model")
	}
	if _, err := renderRequest(&ir.Request{Model: "x"}, false); err == nil {
		t.Error("expected error for missing messages")
	}
}

func TestRenderRequest_StreamFlag(t *testing.T) {
	body, _ := renderRequest(&ir.Request{
		Model:    "claude-opus-4-7",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "Hi")},
	}, true)
	var got map[string]any
	_ = json.Unmarshal(body, &got)
	if got["stream"] != true {
		t.Errorf("expected stream=true, got %v", got["stream"])
	}
}

func TestRenderRequest_ToolChoice(t *testing.T) {
	cases := []struct {
		in   ir.ToolChoice
		want string
	}{
		{ir.ToolChoice{Kind: ir.ToolChoiceAuto}, `{"type":"auto"}`},
		{ir.ToolChoice{Kind: ir.ToolChoiceAny}, `{"type":"any"}`},
		{ir.ToolChoice{Kind: ir.ToolChoiceTool, Name: "lookup"}, `{"type":"tool","name":"lookup"}`},
	}
	for _, c := range cases {
		tc := c.in
		body, err := renderRequest(&ir.Request{
			Model:      "claude-opus-4-7",
			Messages:   ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "Hi")},
			ToolChoice: &tc,
		}, false)
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		// Extract tool_choice subobject from the rendered body.
		var probe struct {
			ToolChoice json.RawMessage `json:"tool_choice"`
		}
		_ = json.Unmarshal(body, &probe)
		if string(probe.ToolChoice) != c.want {
			t.Errorf("tool_choice for kind %q: got %s, want %s", c.in.Kind, probe.ToolChoice, c.want)
		}
	}
}

func TestRenderRequest_CacheControlPreserved(t *testing.T) {
	req := &ir.Request{
		Model: "claude-opus-4-7",
		System: ir.Content{
			&ir.TextBlock{Text: "big static prompt", CacheControl: &ir.CacheControl{Type: "ephemeral"}},
		},
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "Hi")},
	}
	body, err := renderRequest(req, false)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !contains(body, `"cache_control":{"type":"ephemeral"}`) {
		t.Errorf("cache_control breakpoint not preserved in body:\n%s", body)
	}
}

func TestRenderRequest_ServiceTierFromExt(t *testing.T) {
	req := &ir.Request{
		Model:    "claude-opus-4-7",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "Hi")},
		Ext:      ir.ProviderExtensions{Anthropic: &ir.AnthropicExt{ServiceTier: "standard_only"}},
	}
	body, err := renderRequest(req, false)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !contains(body, `"service_tier":"standard_only"`) {
		t.Errorf("service_tier not honored:\n%s", body)
	}
}

func contains(haystack []byte, needle string) bool {
	return bytes.Contains(haystack, []byte(needle))
}
