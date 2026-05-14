package ir

import (
	"encoding/json"
	"testing"
)

func TestToolChoice_Validate(t *testing.T) {
	cases := []struct {
		tc      ToolChoice
		wantErr bool
	}{
		{ToolChoice{Kind: ToolChoiceAuto}, false},
		{ToolChoice{Kind: ToolChoiceAny}, false},
		{ToolChoice{Kind: ToolChoiceNone}, false},
		{ToolChoice{Kind: ToolChoiceTool, Name: "search"}, false},
		{ToolChoice{Kind: ToolChoiceTool}, true},  // missing name
		{ToolChoice{Kind: ToolChoiceAuto, Name: "x"}, true}, // bogus name
		{ToolChoice{Kind: "weird"}, true},
	}
	for _, c := range cases {
		err := c.tc.Validate()
		if (err != nil) != c.wantErr {
			t.Errorf("Validate(%+v): err=%v, wantErr=%v", c.tc, err, c.wantErr)
		}
	}
}

func TestToolChoice_MarshalRejectsInvalid(t *testing.T) {
	tc := ToolChoice{Kind: ToolChoiceTool}
	if _, err := json.Marshal(tc); err == nil {
		t.Fatal("expected marshal to fail when tool kind missing name")
	}
}

func TestToolDef_Roundtrip(t *testing.T) {
	td := ToolDef{
		Name:        "get_weather",
		Description: "Look up current weather",
		InputSchema: map[string]any{
			"type":     "object",
			"required": []any{"location"},
			"properties": map[string]any{
				"location": map[string]any{"type": "string"},
			},
		},
	}
	b, err := json.Marshal(td)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back ToolDef
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.Name != td.Name || back.Description != td.Description {
		t.Fatalf("identity fields lost: %+v", back)
	}
	if back.InputSchema["type"] != "object" {
		t.Fatalf("schema body lost: %#v", back.InputSchema)
	}
}
