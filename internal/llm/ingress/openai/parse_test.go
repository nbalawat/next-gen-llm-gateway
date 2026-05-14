package openai

import (
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

func TestParseRequest_SimpleChat(t *testing.T) {
	req, err := parseRequest([]byte(`{
		"model":"gpt-4o",
		"messages":[
			{"role":"system","content":"Be brief."},
			{"role":"user","content":"Hi"}
		]
	}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if req.Model != "gpt-4o" {
		t.Errorf("model: %q", req.Model)
	}
	if len(req.System) != 1 {
		t.Fatalf("system blocks: %d", len(req.System))
	}
	if tb := req.System[0].(*ir.TextBlock); tb.Text != "Be brief." {
		t.Errorf("system text: %q", tb.Text)
	}
	if len(req.Messages) != 1 || req.Messages[0].Role != ir.RoleUser {
		t.Errorf("messages: %+v", req.Messages)
	}
}

func TestParseRequest_MultimodalContentArray(t *testing.T) {
	req, err := parseRequest([]byte(`{
		"model":"gpt-4o",
		"messages":[{
			"role":"user",
			"content":[
				{"type":"text","text":"What's here?"},
				{"type":"image_url","image_url":{"url":"https://x/y.png"}}
			]
		}]
	}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	c := req.Messages[0].Content
	if len(c) != 2 {
		t.Fatalf("content len: %d", len(c))
	}
	if _, ok := c[0].(*ir.TextBlock); !ok {
		t.Errorf("c[0]: %T", c[0])
	}
	if ib, ok := c[1].(*ir.ImageBlock); !ok || ib.Source.URL != "https://x/y.png" {
		t.Errorf("c[1]: %#v", c[1])
	}
	if !req.Capabilities.Has(ir.CapVision) {
		t.Error("vision should be inferred")
	}
}

func TestParseRequest_ImageDataURI(t *testing.T) {
	req, err := parseRequest([]byte(`{
		"model":"gpt-4o",
		"messages":[{
			"role":"user",
			"content":[
				{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}
			]
		}]
	}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ib := req.Messages[0].Content[0].(*ir.ImageBlock)
	if ib.Source.Type != "base64" || ib.Source.MediaType != "image/png" || ib.Source.Data != "iVBORw0KGgo=" {
		t.Errorf("image source: %+v", ib.Source)
	}
}

func TestParseRequest_ToolUseAndToolResult(t *testing.T) {
	req, err := parseRequest([]byte(`{
		"model":"gpt-4o",
		"messages":[
			{"role":"user","content":"weather?"},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"loc\":\"SF\"}"}}
			]},
			{"role":"tool","tool_call_id":"call_1","content":"72F"},
			{"role":"user","content":"thanks"}
		]
	}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(req.Messages) != 3 {
		// user, assistant(tool_use), user(tool_result + "thanks")
		t.Fatalf("messages: %d", len(req.Messages))
	}
	// Assistant turn contains a ToolUseBlock.
	if _, ok := req.Messages[1].Content[0].(*ir.ToolUseBlock); !ok {
		t.Errorf("assistant content: %T", req.Messages[1].Content[0])
	}
	// Final user turn has ToolResultBlock then TextBlock.
	final := req.Messages[2].Content
	if len(final) != 2 {
		t.Fatalf("final content: %v", final)
	}
	tr, ok := final[0].(*ir.ToolResultBlock)
	if !ok {
		t.Fatalf("expected ToolResultBlock first, got %T", final[0])
	}
	if tr.ToolUseID != "call_1" {
		t.Errorf("tool_use_id: %q", tr.ToolUseID)
	}
	if tb, ok := final[1].(*ir.TextBlock); !ok || tb.Text != "thanks" {
		t.Errorf("trailing text: %#v", final[1])
	}
}

func TestParseRequest_ToolChoiceShapes(t *testing.T) {
	cases := []struct {
		body string
		want ir.ToolChoice
	}{
		{`{"model":"x","messages":[{"role":"user","content":"hi"}],"tool_choice":"auto"}`, ir.ToolChoice{Kind: ir.ToolChoiceAuto}},
		{`{"model":"x","messages":[{"role":"user","content":"hi"}],"tool_choice":"required"}`, ir.ToolChoice{Kind: ir.ToolChoiceAny}},
		{`{"model":"x","messages":[{"role":"user","content":"hi"}],"tool_choice":"none"}`, ir.ToolChoice{Kind: ir.ToolChoiceNone}},
		{`{"model":"x","messages":[{"role":"user","content":"hi"}],"tool_choice":{"type":"function","function":{"name":"lookup"}}}`, ir.ToolChoice{Kind: ir.ToolChoiceTool, Name: "lookup"}},
	}
	for _, c := range cases {
		req, err := parseRequest([]byte(c.body))
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if req.ToolChoice == nil || *req.ToolChoice != c.want {
			t.Errorf("want %+v, got %+v", c.want, req.ToolChoice)
		}
	}
}

func TestParseRequest_StopStringOrArray(t *testing.T) {
	cases := []struct {
		body string
		want []string
	}{
		{`{"model":"x","messages":[{"role":"user","content":"hi"}],"stop":"###"}`, []string{"###"}},
		{`{"model":"x","messages":[{"role":"user","content":"hi"}],"stop":["a","b"]}`, []string{"a", "b"}},
	}
	for _, c := range cases {
		req, err := parseRequest([]byte(c.body))
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if len(req.StopSequences) != len(c.want) {
			t.Errorf("got %v want %v", req.StopSequences, c.want)
		}
	}
}

func TestParseRequest_RejectsBad(t *testing.T) {
	cases := []string{
		`{"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"x"}`,
		`{"model":"x","messages":[{"role":"user","content":"hi"}],"tool_choice":"weird"}`,
		`{"model":"x","messages":[{"role":"function","content":"x"}]}`,
	}
	for _, body := range cases {
		if _, err := parseRequest([]byte(body)); err == nil {
			t.Errorf("expected error for %q", body)
		}
	}
}
