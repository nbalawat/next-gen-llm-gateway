package anthropic

import (
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

func TestParseRequest_StringContent(t *testing.T) {
	body := []byte(`{
		"model":"claude-opus-4-7",
		"system":"You are helpful.",
		"messages":[
			{"role":"user","content":"Hi there"}
		],
		"max_tokens":512
	}`)
	req, err := parseRequest(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if req.Model != "claude-opus-4-7" {
		t.Errorf("model: %q", req.Model)
	}
	if req.MaxTokens == nil || *req.MaxTokens != 512 {
		t.Errorf("max_tokens: %v", req.MaxTokens)
	}
	if len(req.System) != 1 {
		t.Fatalf("system blocks: %d", len(req.System))
	}
	if tb, ok := req.System[0].(*ir.TextBlock); !ok || tb.Text != "You are helpful." {
		t.Errorf("system: %#v", req.System[0])
	}
	if len(req.Messages) != 1 {
		t.Fatalf("messages: %d", len(req.Messages))
	}
	if tb, ok := req.Messages[0].Content[0].(*ir.TextBlock); !ok || tb.Text != "Hi there" {
		t.Errorf("user content: %#v", req.Messages[0].Content[0])
	}
}

func TestParseRequest_ArrayContent(t *testing.T) {
	body := []byte(`{
		"model":"claude-opus-4-7",
		"messages":[{
			"role":"user",
			"content":[
				{"type":"text","text":"What's in this picture?"},
				{"type":"image","source":{"type":"url","url":"https://x/y.png"}}
			]
		}]
	}`)
	req, err := parseRequest(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	c := req.Messages[0].Content
	if len(c) != 2 {
		t.Fatalf("content count: %d", len(c))
	}
	if _, ok := c[0].(*ir.TextBlock); !ok {
		t.Errorf("c[0] type: %T", c[0])
	}
	if _, ok := c[1].(*ir.ImageBlock); !ok {
		t.Errorf("c[1] type: %T", c[1])
	}
	// Vision capability should be inferred.
	if !req.Capabilities.Has(ir.CapVision) {
		t.Error("expected CapVision to be inferred from image block")
	}
}

func TestParseRequest_StreamingInfersCapability(t *testing.T) {
	body := []byte(`{
		"model":"claude-opus-4-7",
		"messages":[{"role":"user","content":"hi"}],
		"stream":true
	}`)
	req, err := parseRequest(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !req.Stream {
		t.Error("stream flag lost")
	}
	if !req.Capabilities.Has(ir.CapStreaming) {
		t.Error("expected CapStreaming to be inferred")
	}
}

func TestParseRequest_ToolsInferCapability(t *testing.T) {
	body := []byte(`{
		"model":"claude-opus-4-7",
		"messages":[{"role":"user","content":"hi"}],
		"tools":[{"name":"search","description":"","input_schema":{"type":"object"}}]
	}`)
	req, err := parseRequest(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !req.Capabilities.Has(ir.CapTools) {
		t.Error("expected CapTools to be inferred from tools[]")
	}
}

func TestParseRequest_RejectsMissingFields(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"no model", `{"messages":[{"role":"user","content":"hi"}]}`},
		{"no messages", `{"model":"x"}`},
		{"bad role", `{"model":"x","messages":[{"role":"system","content":"hi"}]}`},
		{"bad content type", `{"model":"x","messages":[{"role":"user","content":42}]}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := parseRequest([]byte(c.body)); err == nil {
				t.Fatalf("expected error for %s", c.name)
			}
		})
	}
}

func TestParseRequest_ToolChoiceRoundtrip(t *testing.T) {
	body := []byte(`{
		"model":"x",
		"messages":[{"role":"user","content":"hi"}],
		"tool_choice":{"type":"tool","name":"search"}
	}`)
	req, err := parseRequest(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if req.ToolChoice == nil || req.ToolChoice.Kind != ir.ToolChoiceTool || req.ToolChoice.Name != "search" {
		t.Errorf("tool_choice: %+v", req.ToolChoice)
	}
}
