package ir

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestContentBlock_RoundTrip(t *testing.T) {
	cases := []struct {
		name  string
		block ContentBlock
		want  string // canonical wire form
	}{
		{
			"text",
			&TextBlock{Text: "hello"},
			`{"type":"text","text":"hello"}`,
		},
		{
			"text-with-cache",
			&TextBlock{Text: "system prompt", CacheControl: &CacheControl{Type: "ephemeral"}},
			`{"type":"text","text":"system prompt","cache_control":{"type":"ephemeral"}}`,
		},
		{
			"image-base64",
			&ImageBlock{Source: ImageSource{Type: "base64", MediaType: "image/png", Data: "iVBORw0KGgo="}},
			`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}`,
		},
		{
			"image-url",
			&ImageBlock{Source: ImageSource{Type: "url", URL: "https://example.com/i.png"}},
			`{"type":"image","source":{"type":"url","url":"https://example.com/i.png"}}`,
		},
		{
			"tool-use",
			&ToolUseBlock{ID: "toolu_01", Name: "get_weather", Input: map[string]any{"location": "SF"}},
			`{"type":"tool_use","id":"toolu_01","name":"get_weather","input":{"location":"SF"}}`,
		},
		{
			"tool-result",
			&ToolResultBlock{
				ToolUseID: "toolu_01",
				Content:   Content{&TextBlock{Text: "72F sunny"}},
			},
			`{"type":"tool_result","tool_use_id":"toolu_01","content":[{"type":"text","text":"72F sunny"}]}`,
		},
		{
			"tool-result-error",
			&ToolResultBlock{
				ToolUseID: "toolu_02",
				Content:   Content{&TextBlock{Text: "bad zip"}},
				IsError:   true,
			},
			`{"type":"tool_result","tool_use_id":"toolu_02","content":[{"type":"text","text":"bad zip"}],"is_error":true}`,
		},
		{
			"thinking",
			&ThinkingBlock{Thinking: "let me consider...", Signature: "sigABC"},
			`{"type":"thinking","thinking":"let me consider...","signature":"sigABC"}`,
		},
		{
			"document",
			&DocumentBlock{
				Source: DocumentSource{Type: "text", Text: "...body..."},
				Title:  "Q3 report",
			},
			`{"type":"document","source":{"type":"text","text":"...body..."},"title":"Q3 report"}`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, err := json.Marshal(c.block)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if string(b) != c.want {
				t.Fatalf("\n got: %s\nwant: %s", b, c.want)
			}
			back, err := UnmarshalContentBlock(b)
			if err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if !reflect.DeepEqual(back, c.block) {
				t.Fatalf("round-trip mismatch:\n got: %#v\nwant: %#v", back, c.block)
			}
		})
	}
}

func TestContent_PolymorphicSlice(t *testing.T) {
	in := Content{
		&TextBlock{Text: "hi"},
		&ImageBlock{Source: ImageSource{Type: "url", URL: "https://x/y.png"}},
		&ToolUseBlock{ID: "tu1", Name: "search", Input: map[string]any{"q": "weather"}},
	}
	wire, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out Content
	if err := json.Unmarshal(wire, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("\n got: %#v\nwant: %#v", out, in)
	}
}

func TestUnmarshalContentBlock_RejectsUnknownType(t *testing.T) {
	_, err := UnmarshalContentBlock([]byte(`{"type":"refusal","text":"no"}`))
	if err == nil {
		t.Fatal("expected error for unknown block type 'refusal'")
	}
	if !strings.Contains(err.Error(), "unknown content block type") {
		t.Fatalf("error did not identify unknown type: %v", err)
	}
}

func TestUnmarshalContentBlock_RejectsMissingType(t *testing.T) {
	_, err := UnmarshalContentBlock([]byte(`{"text":"hi"}`))
	if err == nil {
		t.Fatal("expected error for missing type field")
	}
}

func TestContent_EmptyMarshalsToArray(t *testing.T) {
	var c Content
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal nil: %v", err)
	}
	if string(b) != "[]" {
		t.Fatalf("nil content should marshal to [], got %s", b)
	}
}
