package anthropic

import (
	"encoding/json"
	"fmt"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// wireResponse is the non-streaming Anthropic Messages response body.
type wireResponse struct {
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	Role         string          `json:"role"`
	Model        string          `json:"model"`
	Content      ir.Content      `json:"content"`
	StopReason   string          `json:"stop_reason"`
	StopSequence string          `json:"stop_sequence"`
	Usage        *ir.Usage       `json:"usage"`
}

func parseResponse(body []byte) (*ir.Response, error) {
	var w wireResponse
	if err := json.Unmarshal(body, &w); err != nil {
		return nil, fmt.Errorf("anthropic: parse response: %w", err)
	}
	if w.Type != "message" && w.Type != "" {
		return nil, fmt.Errorf("anthropic: unexpected response type %q", w.Type)
	}
	role := ir.Role(w.Role)
	if !role.Valid() {
		role = ir.RoleAssistant // be lenient on the role field
	}
	return &ir.Response{
		ID:           w.ID,
		Model:        w.Model,
		Role:         role,
		Content:      w.Content,
		StopReason:   w.StopReason,
		StopSequence: w.StopSequence,
		Usage:        w.Usage,
	}, nil
}

// streamEnvelope decodes the type discriminator of a streaming event.
type streamEnvelope struct {
	Type string `json:"type"`
}

// parseStreamEvent decodes one SSE `data:` payload (the JSON object) into
// an IR Event. The Anthropic streaming protocol uses these event types:
//   message_start, content_block_start, content_block_delta,
//   content_block_stop, message_delta, message_stop, ping, error
func parseStreamEvent(data []byte) (ir.Event, error) {
	var env streamEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("anthropic: stream event envelope: %w", err)
	}
	switch env.Type {
	case "message_start":
		var w struct {
			Message wireResponse `json:"message"`
		}
		if err := json.Unmarshal(data, &w); err != nil {
			return nil, err
		}
		role := ir.Role(w.Message.Role)
		if !role.Valid() {
			role = ir.RoleAssistant
		}
		return &ir.MessageStartEvt{Message: ir.Response{
			ID:    w.Message.ID,
			Model: w.Message.Model,
			Role:  role,
			Usage: w.Message.Usage,
		}}, nil
	case "content_block_start":
		var w struct {
			Index        int             `json:"index"`
			ContentBlock json.RawMessage `json:"content_block"`
		}
		if err := json.Unmarshal(data, &w); err != nil {
			return nil, err
		}
		cb, err := ir.UnmarshalContentBlock(w.ContentBlock)
		if err != nil {
			return nil, fmt.Errorf("anthropic: stream content_block_start: %w", err)
		}
		return &ir.BlockStartEvt{Index: w.Index, ContentBlock: cb}, nil
	case "content_block_delta":
		var w struct {
			Index int             `json:"index"`
			Delta json.RawMessage `json:"delta"`
		}
		if err := json.Unmarshal(data, &w); err != nil {
			return nil, err
		}
		delta, err := ir.UnmarshalDelta(w.Delta)
		if err != nil {
			return nil, fmt.Errorf("anthropic: stream content_block_delta: %w", err)
		}
		return &ir.BlockDeltaEvt{Index: w.Index, Delta: delta}, nil
	case "content_block_stop":
		var w struct {
			Index int `json:"index"`
		}
		if err := json.Unmarshal(data, &w); err != nil {
			return nil, err
		}
		return &ir.BlockStopEvt{Index: w.Index}, nil
	case "message_delta":
		var w struct {
			Delta struct {
				StopReason   string `json:"stop_reason"`
				StopSequence string `json:"stop_sequence"`
			} `json:"delta"`
			Usage *ir.Usage `json:"usage"`
		}
		if err := json.Unmarshal(data, &w); err != nil {
			return nil, err
		}
		return &ir.MessageDeltaEvt{
			StopReason:   w.Delta.StopReason,
			StopSequence: w.Delta.StopSequence,
			Usage:        w.Usage,
		}, nil
	case "message_stop":
		return &ir.MessageStopEvt{}, nil
	case "ping":
		return &ir.PingEvt{}, nil
	case "error":
		var w struct {
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(data, &w); err != nil {
			return nil, err
		}
		return &ir.ErrorEvt{Code: w.Error.Type, Message: w.Error.Message}, nil
	case "":
		return nil, fmt.Errorf("anthropic: stream event missing type")
	default:
		return nil, fmt.Errorf("anthropic: unknown stream event %q", env.Type)
	}
}
