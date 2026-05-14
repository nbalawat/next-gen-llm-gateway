package anthropic

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// renderResponse emits the non-streaming Anthropic Messages response
// body from an IR Response.
type wireResponse struct {
	ID           string     `json:"id"`
	Type         string     `json:"type"`
	Role         string     `json:"role"`
	Model        string     `json:"model"`
	Content      ir.Content `json:"content"`
	StopReason   string     `json:"stop_reason,omitempty"`
	StopSequence string     `json:"stop_sequence,omitempty"`
	Usage        *ir.Usage  `json:"usage,omitempty"`
}

func renderResponse(resp *ir.Response) ([]byte, error) {
	w := wireResponse{
		ID:           resp.ID,
		Type:         "message",
		Role:         string(resp.Role),
		Model:        resp.Model,
		Content:      resp.Content,
		StopReason:   resp.StopReason,
		StopSequence: resp.StopSequence,
		Usage:        resp.Usage,
	}
	return json.Marshal(w)
}

// writeSSEFrame writes one Anthropic SSE frame to w. Each frame has an
// "event:" header carrying the public event name and a "data:" payload
// with the JSON object.
func writeSSEFrame(w io.Writer, eventName string, payload []byte) error {
	if _, err := fmt.Fprintf(w, "event: %s\n", eventName); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
		return err
	}
	return nil
}

// renderEventOutbound serializes an IR event into the Anthropic SSE wire
// shape and writes one frame to w. The IR event names map onto the
// public Anthropic event names (block_* → content_block_*).
func renderEventOutbound(w io.Writer, e ir.Event) error {
	switch ev := e.(type) {
	case *ir.MessageStartEvt:
		payload, err := json.Marshal(struct {
			Type    string      `json:"type"`
			Message ir.Response `json:"message"`
		}{"message_start", anthropicizeMessageStart(ev.Message)})
		if err != nil {
			return err
		}
		return writeSSEFrame(w, "message_start", payload)

	case *ir.BlockStartEvt:
		payload, err := json.Marshal(struct {
			Type         string          `json:"type"`
			Index        int             `json:"index"`
			ContentBlock ir.ContentBlock `json:"content_block"`
		}{"content_block_start", ev.Index, ev.ContentBlock})
		if err != nil {
			return err
		}
		return writeSSEFrame(w, "content_block_start", payload)

	case *ir.BlockDeltaEvt:
		payload, err := json.Marshal(struct {
			Type  string   `json:"type"`
			Index int      `json:"index"`
			Delta ir.Delta `json:"delta"`
		}{"content_block_delta", ev.Index, ev.Delta})
		if err != nil {
			return err
		}
		return writeSSEFrame(w, "content_block_delta", payload)

	case *ir.BlockStopEvt:
		payload, err := json.Marshal(struct {
			Type  string `json:"type"`
			Index int    `json:"index"`
		}{"content_block_stop", ev.Index})
		if err != nil {
			return err
		}
		return writeSSEFrame(w, "content_block_stop", payload)

	case *ir.MessageDeltaEvt:
		payload, err := json.Marshal(struct {
			Type  string `json:"type"`
			Delta struct {
				StopReason   string `json:"stop_reason,omitempty"`
				StopSequence string `json:"stop_sequence,omitempty"`
			} `json:"delta"`
			Usage *ir.Usage `json:"usage,omitempty"`
		}{
			Type: "message_delta",
			Delta: struct {
				StopReason   string `json:"stop_reason,omitempty"`
				StopSequence string `json:"stop_sequence,omitempty"`
			}{ev.StopReason, ev.StopSequence},
			Usage: ev.Usage,
		})
		if err != nil {
			return err
		}
		return writeSSEFrame(w, "message_delta", payload)

	case *ir.MessageStopEvt:
		return writeSSEFrame(w, "message_stop", []byte(`{"type":"message_stop"}`))

	case *ir.PingEvt:
		return writeSSEFrame(w, "ping", []byte(`{"type":"ping"}`))

	case *ir.ErrorEvt:
		payload, err := json.Marshal(struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}{
			Type: "error",
			Error: struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			}{ev.Code, ev.Message},
		})
		if err != nil {
			return err
		}
		return writeSSEFrame(w, "error", payload)

	default:
		return fmt.Errorf("anthropic ingress: cannot render event %T", e)
	}
}

// anthropicizeMessageStart shapes the IR Response into the partial
// Response object Anthropic includes in message_start frames (no
// content yet; usage seeded with input_tokens).
func anthropicizeMessageStart(r ir.Response) ir.Response {
	out := r
	out.Content = ir.Content{}
	out.StopReason = ""
	out.StopSequence = ""
	return out
}
