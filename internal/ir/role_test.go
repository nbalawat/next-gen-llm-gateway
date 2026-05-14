package ir

import (
	"encoding/json"
	"testing"
)

func TestRole_MarshalUnmarshal(t *testing.T) {
	cases := []struct {
		role Role
		want string
	}{
		{RoleUser, `"user"`},
		{RoleAssistant, `"assistant"`},
	}
	for _, c := range cases {
		t.Run(string(c.role), func(t *testing.T) {
			b, err := json.Marshal(c.role)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if string(b) != c.want {
				t.Fatalf("got %s, want %s", b, c.want)
			}
			var back Role
			if err := json.Unmarshal(b, &back); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if back != c.role {
				t.Fatalf("round-trip got %q, want %q", back, c.role)
			}
		})
	}
}

func TestRole_RejectsUnknown(t *testing.T) {
	if _, err := json.Marshal(Role("system")); err == nil {
		t.Fatal("expected marshal to reject 'system' role; system content lives in Request.System")
	}
	var r Role
	if err := json.Unmarshal([]byte(`"tool"`), &r); err == nil {
		t.Fatal("expected unmarshal to reject 'tool' role; tool results are ToolResultBlock in user messages")
	}
}
