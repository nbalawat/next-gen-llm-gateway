package ir

import (
	"encoding/json"
	"testing"
)

func TestBlockDelta_TextRoundtrip(t *testing.T) {
	e := &BlockDeltaEvt{Index: 0, Delta: &TextDelta{Text: "Hel"}}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"type":"block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}`
	if string(b) != want {
		t.Fatalf("\n got: %s\nwant: %s", b, want)
	}
	var back BlockDeltaEvt
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.Index != 0 {
		t.Fatalf("index lost: %d", back.Index)
	}
	td, ok := back.Delta.(*TextDelta)
	if !ok {
		t.Fatalf("delta type lost: %T", back.Delta)
	}
	if td.Text != "Hel" {
		t.Fatalf("delta text lost: %q", td.Text)
	}
}

func TestBlockDelta_InputJSON(t *testing.T) {
	e := &BlockDeltaEvt{Index: 1, Delta: &InputJSONDelta{PartialJSON: `{"loc":`}}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back BlockDeltaEvt
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	id, ok := back.Delta.(*InputJSONDelta)
	if !ok {
		t.Fatalf("delta type: %T", back.Delta)
	}
	if id.PartialJSON != `{"loc":` {
		t.Fatalf("partial json lost: %q", id.PartialJSON)
	}
}

func TestBlockStart_RoundtripWithContentBlock(t *testing.T) {
	e := &BlockStartEvt{
		Index:        2,
		ContentBlock: &ToolUseBlock{ID: "tu_X", Name: "search", Input: map[string]any{}},
	}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back BlockStartEvt
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.Index != 2 {
		t.Fatalf("index lost")
	}
	tub, ok := back.ContentBlock.(*ToolUseBlock)
	if !ok {
		t.Fatalf("block type lost: %T", back.ContentBlock)
	}
	if tub.Name != "search" {
		t.Fatalf("tool name lost: %q", tub.Name)
	}
}

func TestEvent_KindTagsStable(t *testing.T) {
	events := []Event{
		&MessageStartEvt{Message: Response{ID: "msg_X", Model: "m", Role: RoleAssistant}},
		&BlockStartEvt{Index: 0, ContentBlock: &TextBlock{Text: ""}},
		&BlockDeltaEvt{Index: 0, Delta: &TextDelta{Text: "hi"}},
		&BlockStopEvt{Index: 0},
		&MessageDeltaEvt{StopReason: "end_turn", Usage: &Usage{InputTokens: 5, OutputTokens: 1}},
		&MessageStopEvt{},
		&PingEvt{},
		&ErrorEvt{Code: "upstream_error", Message: "x"},
	}
	wantKinds := []EventKind{
		EventMessageStart, EventBlockStart, EventBlockDelta, EventBlockStop,
		EventMessageDelta, EventMessageStop, EventPing, EventError,
	}
	for i, e := range events {
		if e.EventKind() != wantKinds[i] {
			t.Errorf("event %d: got %q, want %q", i, e.EventKind(), wantKinds[i])
		}
		if _, err := json.Marshal(e); err != nil {
			t.Errorf("event %d marshal: %v", i, err)
		}
	}
}

func TestUsage_Add(t *testing.T) {
	u := Usage{InputTokens: 10, OutputTokens: 2}
	u.Add(Usage{InputTokens: 0, OutputTokens: 3, CacheReadInputTokens: 7})
	if u.InputTokens != 10 || u.OutputTokens != 5 || u.CacheReadInputTokens != 7 {
		t.Fatalf("accumulated wrong: %+v", u)
	}
}
