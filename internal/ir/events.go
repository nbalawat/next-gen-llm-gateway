package ir

import (
	"encoding/json"
	"fmt"
)

// EventKind tags a streaming event. The IR event stream mirrors
// Anthropic's protocol because it is the strictly more expressive of
// the streaming families; OpenAI deltas and Gemini deltas project up
// into these events on ingress to the IR.
type EventKind string

const (
	EventMessageStart EventKind = "message_start"
	EventBlockStart   EventKind = "block_start"
	EventBlockDelta   EventKind = "block_delta"
	EventBlockStop    EventKind = "block_stop"
	EventMessageDelta EventKind = "message_delta"
	EventMessageStop  EventKind = "message_stop"
	EventPing         EventKind = "ping"
	EventError        EventKind = "error"
)

// Event is the sealed interface for streaming events.
type Event interface {
	EventKind() EventKind
	isEvent()
}

// MessageStartEvt is emitted once at the start of a response, carrying
// the seeded Response metadata.
type MessageStartEvt struct {
	Message Response `json:"message"`
}

func (*MessageStartEvt) EventKind() EventKind { return EventMessageStart }
func (*MessageStartEvt) isEvent()             {}
func (e *MessageStartEvt) MarshalJSON() ([]byte, error) {
	type alias MessageStartEvt
	return json.Marshal(struct {
		Type EventKind `json:"type"`
		*alias
	}{EventMessageStart, (*alias)(e)})
}

// BlockStartEvt opens a new content block at a given index.
type BlockStartEvt struct {
	Index        int          `json:"index"`
	ContentBlock ContentBlock `json:"content_block"`
}

func (*BlockStartEvt) EventKind() EventKind { return EventBlockStart }
func (*BlockStartEvt) isEvent()             {}
func (e *BlockStartEvt) MarshalJSON() ([]byte, error) {
	type alias BlockStartEvt
	return json.Marshal(struct {
		Type EventKind `json:"type"`
		*alias
	}{EventBlockStart, (*alias)(e)})
}

func (e *BlockStartEvt) UnmarshalJSON(data []byte) error {
	var probe struct {
		Index        int             `json:"index"`
		ContentBlock json.RawMessage `json:"content_block"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return err
	}
	e.Index = probe.Index
	cb, err := UnmarshalContentBlock(probe.ContentBlock)
	if err != nil {
		return fmt.Errorf("ir: block_start.content_block: %w", err)
	}
	e.ContentBlock = cb
	return nil
}

// DeltaKind tags BlockDeltaEvt.Delta.
type DeltaKind string

const (
	DeltaText      DeltaKind = "text_delta"
	DeltaInputJSON DeltaKind = "input_json_delta"
	DeltaThinking  DeltaKind = "thinking_delta"
	DeltaSignature DeltaKind = "signature_delta"
	DeltaCitations DeltaKind = "citations_delta"
)

// Delta is the sealed interface for block-delta payloads.
type Delta interface {
	DeltaKind() DeltaKind
	isDelta()
}

type TextDelta struct {
	Text string `json:"text"`
}

func (*TextDelta) DeltaKind() DeltaKind { return DeltaText }
func (*TextDelta) isDelta()             {}
func (d *TextDelta) MarshalJSON() ([]byte, error) {
	type alias TextDelta
	return json.Marshal(struct {
		Type DeltaKind `json:"type"`
		*alias
	}{DeltaText, (*alias)(d)})
}

// InputJSONDelta carries partial JSON text for a tool_use block's input
// being streamed in chunks; the consumer concatenates and parses at
// block_stop. This is the OpenAI/Anthropic shared streaming idiom for
// tool args.
type InputJSONDelta struct {
	PartialJSON string `json:"partial_json"`
}

func (*InputJSONDelta) DeltaKind() DeltaKind { return DeltaInputJSON }
func (*InputJSONDelta) isDelta()             {}
func (d *InputJSONDelta) MarshalJSON() ([]byte, error) {
	type alias InputJSONDelta
	return json.Marshal(struct {
		Type DeltaKind `json:"type"`
		*alias
	}{DeltaInputJSON, (*alias)(d)})
}

type ThinkingDelta struct {
	Thinking string `json:"thinking"`
}

func (*ThinkingDelta) DeltaKind() DeltaKind { return DeltaThinking }
func (*ThinkingDelta) isDelta()             {}
func (d *ThinkingDelta) MarshalJSON() ([]byte, error) {
	type alias ThinkingDelta
	return json.Marshal(struct {
		Type DeltaKind `json:"type"`
		*alias
	}{DeltaThinking, (*alias)(d)})
}

type SignatureDelta struct {
	Signature string `json:"signature"`
}

func (*SignatureDelta) DeltaKind() DeltaKind { return DeltaSignature }
func (*SignatureDelta) isDelta()             {}
func (d *SignatureDelta) MarshalJSON() ([]byte, error) {
	type alias SignatureDelta
	return json.Marshal(struct {
		Type DeltaKind `json:"type"`
		*alias
	}{DeltaSignature, (*alias)(d)})
}

// UnmarshalDelta decodes one delta payload by its tag.
func UnmarshalDelta(data []byte) (Delta, error) {
	var probe struct {
		Type DeltaKind `json:"type"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil, err
	}
	switch probe.Type {
	case DeltaText:
		var d TextDelta
		if err := json.Unmarshal(data, &d); err != nil {
			return nil, err
		}
		return &d, nil
	case DeltaInputJSON:
		var d InputJSONDelta
		if err := json.Unmarshal(data, &d); err != nil {
			return nil, err
		}
		return &d, nil
	case DeltaThinking:
		var d ThinkingDelta
		if err := json.Unmarshal(data, &d); err != nil {
			return nil, err
		}
		return &d, nil
	case DeltaSignature:
		var d SignatureDelta
		if err := json.Unmarshal(data, &d); err != nil {
			return nil, err
		}
		return &d, nil
	case "":
		return nil, fmt.Errorf("delta missing 'type' field")
	default:
		return nil, fmt.Errorf("unknown delta type %q", probe.Type)
	}
}

// BlockDeltaEvt carries an incremental update to the block at Index.
type BlockDeltaEvt struct {
	Index int   `json:"index"`
	Delta Delta `json:"delta"`
}

func (*BlockDeltaEvt) EventKind() EventKind { return EventBlockDelta }
func (*BlockDeltaEvt) isEvent()             {}
func (e *BlockDeltaEvt) MarshalJSON() ([]byte, error) {
	type alias BlockDeltaEvt
	return json.Marshal(struct {
		Type EventKind `json:"type"`
		*alias
	}{EventBlockDelta, (*alias)(e)})
}
func (e *BlockDeltaEvt) UnmarshalJSON(data []byte) error {
	var probe struct {
		Index int             `json:"index"`
		Delta json.RawMessage `json:"delta"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return err
	}
	e.Index = probe.Index
	d, err := UnmarshalDelta(probe.Delta)
	if err != nil {
		return fmt.Errorf("ir: block_delta.delta: %w", err)
	}
	e.Delta = d
	return nil
}

type BlockStopEvt struct {
	Index int `json:"index"`
}

func (*BlockStopEvt) EventKind() EventKind { return EventBlockStop }
func (*BlockStopEvt) isEvent()             {}
func (e *BlockStopEvt) MarshalJSON() ([]byte, error) {
	type alias BlockStopEvt
	return json.Marshal(struct {
		Type EventKind `json:"type"`
		*alias
	}{EventBlockStop, (*alias)(e)})
}

// MessageDeltaEvt updates message-level metadata (stop reason, usage tail).
type MessageDeltaEvt struct {
	StopReason   string `json:"stop_reason,omitempty"`
	StopSequence string `json:"stop_sequence,omitempty"`
	Usage        *Usage `json:"usage,omitempty"`
}

func (*MessageDeltaEvt) EventKind() EventKind { return EventMessageDelta }
func (*MessageDeltaEvt) isEvent()             {}
func (e *MessageDeltaEvt) MarshalJSON() ([]byte, error) {
	type alias MessageDeltaEvt
	return json.Marshal(struct {
		Type EventKind `json:"type"`
		*alias
	}{EventMessageDelta, (*alias)(e)})
}

type MessageStopEvt struct{}

func (*MessageStopEvt) EventKind() EventKind { return EventMessageStop }
func (*MessageStopEvt) isEvent()             {}
func (e *MessageStopEvt) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type EventKind `json:"type"`
	}{EventMessageStop})
}

type PingEvt struct{}

func (*PingEvt) EventKind() EventKind { return EventPing }
func (*PingEvt) isEvent()             {}
func (e *PingEvt) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type EventKind `json:"type"`
	}{EventPing})
}

// ErrorEvt surfaces an upstream error mid-stream. Per the design,
// when the gateway has already committed to a provider (first token
// emitted), this is propagated downstream rather than failed over.
type ErrorEvt struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (*ErrorEvt) EventKind() EventKind { return EventError }
func (*ErrorEvt) isEvent()             {}
func (e *ErrorEvt) MarshalJSON() ([]byte, error) {
	type alias ErrorEvt
	return json.Marshal(struct {
		Type  EventKind `json:"type"`
		Error *alias    `json:"error"`
	}{EventError, (*alias)(e)})
}
