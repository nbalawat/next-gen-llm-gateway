package gemini

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

func TestRenderRequest_SystemAsInstruction(t *testing.T) {
	body, err := renderRequest(&ir.Request{
		Model:    "gemini-2.5-pro",
		System:   ir.Content{&ir.TextBlock{Text: "Be helpful"}},
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "Hi")},
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(string(body), `"systemInstruction":{"parts":[{"text":"Be helpful"}]}`) {
		t.Errorf("systemInstruction missing or wrong:\n%s", body)
	}
	if strings.Contains(string(body), `"role":"system"`) {
		t.Error("system should not appear as a contents entry")
	}
}

func TestRenderRequest_RoleMapping(t *testing.T) {
	body, err := renderRequest(&ir.Request{
		Model: "gemini-2.5-pro",
		Messages: ir.Messages{
			ir.SimpleTextMessage(ir.RoleUser, "hi"),
			ir.SimpleTextMessage(ir.RoleAssistant, "hello"),
		},
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	var got struct {
		Contents []struct{ Role string } `json:"contents"`
	}
	_ = json.Unmarshal(body, &got)
	if len(got.Contents) != 2 {
		t.Fatalf("contents: %v", got.Contents)
	}
	if got.Contents[0].Role != "user" || got.Contents[1].Role != "model" {
		t.Errorf("roles: %+v", got.Contents)
	}
}

func TestRenderRequest_GenerationConfig(t *testing.T) {
	maxTok := 256
	temp := 0.7
	body, _ := renderRequest(&ir.Request{
		Model:         "gemini-2.5-pro",
		Messages:      ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
		MaxTokens:     &maxTok,
		Temperature:   &temp,
		StopSequences: []string{"###"},
	})
	if !strings.Contains(string(body), `"maxOutputTokens":256`) {
		t.Errorf("maxOutputTokens missing:\n%s", body)
	}
	if !strings.Contains(string(body), `"temperature":0.7`) {
		t.Errorf("temperature missing:\n%s", body)
	}
	if !strings.Contains(string(body), `"stopSequences":["###"]`) {
		t.Errorf("stopSequences missing:\n%s", body)
	}
}

func TestRenderRequest_ToolsAndToolChoice(t *testing.T) {
	tc := ir.ToolChoice{Kind: ir.ToolChoiceTool, Name: "lookup"}
	body, _ := renderRequest(&ir.Request{
		Model:    "gemini-2.5-pro",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
		Tools: []ir.ToolDef{
			{Name: "lookup", Description: "x", InputSchema: map[string]any{"type": "object"}},
		},
		ToolChoice: &tc,
	})
	if !strings.Contains(string(body), `"functionDeclarations":[{"name":"lookup"`) {
		t.Errorf("functionDeclarations missing:\n%s", body)
	}
	if !strings.Contains(string(body), `"mode":"ANY"`) || !strings.Contains(string(body), `"allowedFunctionNames":["lookup"]`) {
		t.Errorf("functionCallingConfig missing/wrong:\n%s", body)
	}
}

func TestRenderRequest_ToolUseFromAssistant(t *testing.T) {
	body, err := renderRequest(&ir.Request{
		Model: "gemini-2.5-pro",
		Messages: ir.Messages{
			ir.SimpleTextMessage(ir.RoleUser, "weather?"),
			{Role: ir.RoleAssistant, Content: ir.Content{
				&ir.ToolUseBlock{ID: "x", Name: "get_weather", Input: map[string]any{"loc": "SF"}},
			}},
			{Role: ir.RoleUser, Content: ir.Content{
				&ir.ToolResultBlock{ToolUseID: "get_weather", Content: ir.Content{&ir.TextBlock{Text: "72F"}}},
			}},
		},
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(string(body), `"functionCall":{"name":"get_weather","args":{"loc":"SF"}}`) {
		t.Errorf("functionCall part missing:\n%s", body)
	}
	if !strings.Contains(string(body), `"functionResponse":{"name":"get_weather","response":{"result":"72F"}}`) {
		t.Errorf("functionResponse part missing:\n%s", body)
	}
}

func TestRenderRequest_InlineImage(t *testing.T) {
	body, err := renderRequest(&ir.Request{
		Model: "gemini-2.5-pro",
		Messages: ir.Messages{{
			Role: ir.RoleUser,
			Content: ir.Content{
				&ir.TextBlock{Text: "what's in this?"},
				&ir.ImageBlock{Source: ir.ImageSource{Type: "base64", MediaType: "image/png", Data: "abc=="}},
			},
		}},
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(string(body), `"inlineData":{"mimeType":"image/png","data":"abc=="}`) {
		t.Errorf("inlineData missing:\n%s", body)
	}
}

func TestRenderRequest_SafetySettings(t *testing.T) {
	body, _ := renderRequest(&ir.Request{
		Model:    "gemini-2.5-pro",
		Messages: ir.Messages{ir.SimpleTextMessage(ir.RoleUser, "hi")},
		Ext: ir.ProviderExtensions{Gemini: &ir.GeminiExt{
			SafetySettings: []ir.GeminiSafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_NONE"}},
		}},
	})
	if !strings.Contains(string(body), `"safetySettings":[{"category":"HARM_CATEGORY_HARASSMENT","threshold":"BLOCK_NONE"}]`) {
		t.Errorf("safetySettings missing:\n%s", body)
	}
}

func TestParseResponse_BasicAndUsage(t *testing.T) {
	body := []byte(`{
		"candidates":[{
			"content":{"role":"model","parts":[{"text":"Hello"}]},
			"finishReason":"STOP","index":0
		}],
		"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4},
		"modelVersion":"gemini-2.5-pro-001"
	}`)
	resp, err := parseResponse(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	tb := resp.Content[0].(*ir.TextBlock)
	if tb.Text != "Hello" {
		t.Errorf("text: %q", tb.Text)
	}
	if resp.StopReason != "end_turn" {
		t.Errorf("stop_reason: %q", resp.StopReason)
	}
	if resp.Usage.InputTokens != 3 || resp.Usage.OutputTokens != 1 {
		t.Errorf("usage: %+v", resp.Usage)
	}
}

func TestParseResponse_FunctionCall(t *testing.T) {
	body := []byte(`{
		"candidates":[{
			"content":{"role":"model","parts":[{"functionCall":{"name":"f","args":{"x":1}}}]},
			"finishReason":"STOP","index":0
		}]
	}`)
	resp, err := parseResponse(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	tu := resp.Content[0].(*ir.ToolUseBlock)
	if tu.Name != "f" {
		t.Errorf("name: %q", tu.Name)
	}
	if tu.Input["x"].(float64) != 1 {
		t.Errorf("input: %v", tu.Input)
	}
}
