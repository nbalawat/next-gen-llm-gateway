package ir

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestCapabilitySet_MissingOrderedAndStable(t *testing.T) {
	required := NewCapabilitySet(CapVision, CapTools, CapThinking, CapStreaming)
	declared := NewCapabilitySet(CapStreaming, CapTools)
	missing := required.Missing(declared)
	want := []Capability{CapThinking, CapVision} // sorted alphabetically
	if !reflect.DeepEqual(missing, want) {
		t.Fatalf("got %v, want %v", missing, want)
	}
}

func TestCapabilitySet_Identical(t *testing.T) {
	required := NewCapabilitySet(CapStreaming, CapTools)
	declared := NewCapabilitySet(CapTools, CapStreaming)
	if got := required.Missing(declared); len(got) != 0 {
		t.Fatalf("expected no missing, got %v", got)
	}
}

func TestCapabilitySet_JSONStable(t *testing.T) {
	s := NewCapabilitySet(CapVision, CapStreaming, CapTools)
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `["streaming","tools","vision"]` // alphabetic
	if string(b) != want {
		t.Fatalf("got %s, want %s", b, want)
	}
	var back CapabilitySet
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(s, back) {
		t.Fatalf("round-trip lost data")
	}
}

func TestCapabilityMismatch_ErrorFormat(t *testing.T) {
	e := &CapabilityMismatch{
		RequestedModel: "tier-1-vision",
		Provider:       "openai",
		Missing:        []Capability{CapThinking, CapVision},
	}
	got := e.Error()
	want := `capability mismatch: provider "openai" is missing [thinking, vision] for model "tier-1-vision"`
	if got != want {
		t.Fatalf("\n got: %s\nwant: %s", got, want)
	}
}
