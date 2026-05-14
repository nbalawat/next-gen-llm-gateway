package protocol

import (
	"encoding/json"
	"testing"
)

func TestMessage_RequestKind(t *testing.T) {
	r, err := NewRequest(json.RawMessage(`1`), "initialize", InitializeParams{ProtocolVersion: ProtocolVersion})
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if !r.IsRequest() || r.IsNotification() || r.IsResponse() {
		t.Errorf("classification wrong: %+v", r)
	}
	if r.JSONRPC != JSONRPCVersion {
		t.Errorf("jsonrpc: %q", r.JSONRPC)
	}
}

func TestMessage_NotificationKind(t *testing.T) {
	n, _ := NewNotification(MethodNotifyInitialized, nil)
	if n.IsRequest() || !n.IsNotification() {
		t.Errorf("classification wrong: %+v", n)
	}
}

func TestMessage_ResponseKind(t *testing.T) {
	resp, _ := NewResultResponse(json.RawMessage(`"x"`), map[string]string{"k": "v"})
	if resp.IsRequest() || !resp.IsResponse() {
		t.Errorf("classification wrong: %+v", resp)
	}
	if resp.Method != "" {
		t.Errorf("response should have empty method, got %q", resp.Method)
	}
}

func TestErrorResponse_StructuredData(t *testing.T) {
	resp := NewErrorResponse(json.RawMessage(`1`), CodeMethodNotFound, "no such", map[string]any{"hint": "x"})
	if resp.Error == nil {
		t.Fatal("error nil")
	}
	if resp.Error.Code != CodeMethodNotFound {
		t.Errorf("code: %d", resp.Error.Code)
	}
	if string(resp.Error.Data) != `{"hint":"x"}` {
		t.Errorf("data: %s", resp.Error.Data)
	}
}

func TestToolCallParams_Roundtrip(t *testing.T) {
	p := ToolCallParams{Name: "search", Arguments: map[string]any{"q": "hi"}}
	b, _ := json.Marshal(p)
	if string(b) != `{"name":"search","arguments":{"q":"hi"}}` {
		t.Errorf("marshal: %s", b)
	}
	var back ToolCallParams
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.Name != p.Name || back.Arguments["q"] != "hi" {
		t.Errorf("roundtrip lost: %+v", back)
	}
}

func TestInitializeResult_Capabilities(t *testing.T) {
	r := InitializeResult{
		ProtocolVersion: ProtocolVersion,
		Capabilities: ServerCapabilities{
			Tools:     &ToolsCapability{ListChanged: true},
			Resources: &ResourcesCapability{Subscribe: true, ListChanged: true},
		},
		ServerInfo: Implementation{Name: "agent-mcp-gateway", Version: "0.1.0"},
	}
	b, _ := json.Marshal(r)
	got := string(b)
	if !contains(got, `"tools":{"listChanged":true}`) {
		t.Errorf("tools cap missing: %s", got)
	}
	if !contains(got, `"resources":{"subscribe":true,"listChanged":true}`) {
		t.Errorf("resources cap missing: %s", got)
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0
}
func indexOf(s, sub string) int {
	if len(sub) == 0 || len(s) < len(sub) {
		return -1
	}
outer:
	for i := 0; i <= len(s)-len(sub); i++ {
		for j := 0; j < len(sub); j++ {
			if s[i+j] != sub[j] {
				continue outer
			}
		}
		return i
	}
	return -1
}
