package ir

import (
	"encoding/json"
	"fmt"
)

// Role identifies who produced a message.
//
// The IR uses only User and Assistant. System content lives in the
// top-level Request.System field, not as a message role. Tool results
// are represented as ToolResultBlock content inside a User message
// (matching the Anthropic model). OpenAI's "system" and "tool" roles
// are translated on ingress.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

func (r Role) Valid() bool {
	switch r {
	case RoleUser, RoleAssistant:
		return true
	}
	return false
}

func (r Role) MarshalJSON() ([]byte, error) {
	if !r.Valid() {
		return nil, fmt.Errorf("ir: invalid role %q", string(r))
	}
	return json.Marshal(string(r))
}

func (r *Role) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	role := Role(s)
	if !role.Valid() {
		return fmt.Errorf("ir: invalid role %q", s)
	}
	*r = role
	return nil
}
