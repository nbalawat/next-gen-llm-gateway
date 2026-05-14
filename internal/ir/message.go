package ir

import "encoding/json"

// Message is a single turn in the conversation. Content is always a
// list of typed blocks. Plain-text ingress (OpenAI's flat string
// content) is normalized to a single TextBlock on parse.
type Message struct {
	Role    Role    `json:"role"`
	Content Content `json:"content"`
}

// SimpleTextMessage is a convenience constructor for tests and
// utilities that need to build a single-text-block message. Real
// ingress code parses into the full Content structure.
func SimpleTextMessage(role Role, text string) Message {
	return Message{Role: role, Content: Content{&TextBlock{Text: text}}}
}

// Messages is a slice with stable JSON shape (always an array).
type Messages []Message

func (m Messages) MarshalJSON() ([]byte, error) {
	if m == nil {
		return []byte("[]"), nil
	}
	type alias []Message
	return json.Marshal(alias(m))
}
