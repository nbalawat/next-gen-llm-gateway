package registry

import (
	"errors"
	"reflect"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/protocol"
)

func TestRegisterAndListServers(t *testing.T) {
	r := New()
	r.RegisterServer(UpstreamServer{ID: "pg", Transport: TransportStdio, Argv: []string{"echo"}})
	r.RegisterServer(UpstreamServer{ID: "github", Transport: TransportStdio, Argv: []string{"echo"}})

	got := r.ListServers()
	want := []string{"github", "pg"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestSetServerTools_NamespacesAndReplacesOnUpdate(t *testing.T) {
	r := New()
	r.RegisterServer(UpstreamServer{
		ID:             "pg",
		Transport:      TransportStdio,
		SensitiveTools: map[string]bool{"write_row": true},
	})
	r.SetServerTools("pg", []protocol.Tool{
		{Name: "query", InputSchema: map[string]any{"type": "object"}},
		{Name: "write_row", InputSchema: map[string]any{"type": "object"}},
	})

	tools := r.ListTools()
	if len(tools) != 2 {
		t.Fatalf("tools: %v", tools)
	}
	gotNames := []string{tools[0].QualifiedName, tools[1].QualifiedName}
	wantNames := []string{"pg__query", "pg__write_row"}
	if !reflect.DeepEqual(gotNames, wantNames) {
		t.Errorf("qualified names: %v, want %v", gotNames, wantNames)
	}

	// Sensitivity propagated.
	if !tools[1].Sensitive {
		t.Errorf("write_row should be flagged sensitive: %+v", tools[1])
	}
	if tools[0].Sensitive {
		t.Errorf("query should not be flagged sensitive: %+v", tools[0])
	}

	// Updating tools replaces the old set.
	r.SetServerTools("pg", []protocol.Tool{
		{Name: "ping", InputSchema: map[string]any{"type": "object"}},
	})
	tools = r.ListTools()
	if len(tools) != 1 || tools[0].QualifiedName != "pg__ping" {
		t.Errorf("after update: %+v", tools)
	}
}

func TestLookupTool(t *testing.T) {
	r := New()
	r.RegisterServer(UpstreamServer{ID: "x"})
	r.SetServerTools("x", []protocol.Tool{{Name: "a"}, {Name: "b"}})

	te, err := r.LookupTool("x__a")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if te.ServerID != "x" || te.Tool.Name != "a" {
		t.Errorf("entry: %+v", te)
	}
	if _, err := r.LookupTool("x__zzz"); !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound, got %v", err)
	}
}

func TestSetServerToolsOnUnknownServerIsNoop(t *testing.T) {
	r := New()
	r.SetServerTools("ghost", []protocol.Tool{{Name: "x"}})
	if got := r.ListTools(); len(got) != 0 {
		t.Errorf("expected no tools for unregistered server: %v", got)
	}
}

func TestListToolsSorted(t *testing.T) {
	r := New()
	r.RegisterServer(UpstreamServer{ID: "z"})
	r.RegisterServer(UpstreamServer{ID: "a"})
	r.SetServerTools("z", []protocol.Tool{{Name: "tool"}})
	r.SetServerTools("a", []protocol.Tool{{Name: "tool"}})
	tools := r.ListTools()
	if tools[0].QualifiedName != "a__tool" || tools[1].QualifiedName != "z__tool" {
		t.Errorf("not sorted: %+v", tools)
	}
}
