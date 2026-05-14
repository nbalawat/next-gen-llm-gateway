package server

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/approval"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/protocol"
	mcpreg "github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/registry"
)

func setupApprovalDispatcher(t *testing.T) (*Dispatcher, *protocolStub, *approval.MemoryStore) {
	t.Helper()
	reg := mcpreg.New()
	reg.RegisterServer(mcpreg.UpstreamServer{
		ID:             "pg",
		Transport:      mcpreg.TransportStdio,
		SensitiveTools: map[string]bool{"write_row": true},
	})
	tools := []protocol.Tool{
		{Name: "query", InputSchema: map[string]any{"type": "object"}},
		{Name: "write_row", InputSchema: map[string]any{"type": "object"}},
	}
	client, stub := newStubBackedUpstream(t, tools)
	d := NewDispatcher(reg)
	d.Clients["pg"] = client
	if err := d.Bootstrap(context.Background(), protocol.Implementation{Name: "t", Version: "0"}); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	store := approval.NewMemoryStore()
	d.Approver = store
	d.ApprovalTimeout = 1 * time.Second
	return d, stub, store
}

func TestDispatcher_ApprovalAllowProceeds(t *testing.T) {
	d, stub, store := setupApprovalDispatcher(t)

	var wg sync.WaitGroup
	var got protocol.ToolCallResult
	var callErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		got, callErr = d.CallTool(context.Background(), "pg__write_row", map[string]any{"id": 1})
	}()

	var approvals []approval.Request
	for i := 0; i < 50; i++ {
		approvals, _ = store.List(context.Background(), approval.Filter{OnlyOpen: true})
		if len(approvals) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(approvals) != 1 {
		t.Fatalf("expected 1 open approval, got %d", len(approvals))
	}
	if approvals[0].Tool != "write_row" {
		t.Errorf("approval tool: %q", approvals[0].Tool)
	}

	if _, err := store.Decide(context.Background(), approvals[0].ID, approval.DecisionAllow, "operator", "ok"); err != nil {
		t.Fatalf("decide: %v", err)
	}
	wg.Wait()
	if callErr != nil {
		t.Fatalf("call: %v", callErr)
	}
	if got.IsError {
		t.Errorf("expected non-error result, got: %+v", got)
	}
	if len(got.Content) == 0 || got.Content[0].Text != "ok:write_row" {
		t.Errorf("content: %+v", got.Content)
	}
	calls := stub.Calls()
	if len(calls) != 1 || calls[0].Name != "write_row" {
		t.Errorf("upstream calls: %v", calls)
	}
}

func TestDispatcher_ApprovalDenyShortCircuits(t *testing.T) {
	d, stub, store := setupApprovalDispatcher(t)

	var got protocol.ToolCallResult
	var callErr error
	done := make(chan struct{})
	go func() {
		got, callErr = d.CallTool(context.Background(), "pg__write_row", map[string]any{"id": 2})
		close(done)
	}()

	var approvals []approval.Request
	for i := 0; i < 50; i++ {
		approvals, _ = store.List(context.Background(), approval.Filter{OnlyOpen: true})
		if len(approvals) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(approvals) != 1 {
		t.Fatalf("expected pending approval; got %v", approvals)
	}
	_, _ = store.Decide(context.Background(), approvals[0].ID, approval.DecisionDeny, "operator", "forbidden")

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("call did not return after deny")
	}
	if callErr != nil {
		t.Errorf("deny should return ok-error in result not Go error; got %v", callErr)
	}
	if !got.IsError {
		t.Errorf("expected isError=true on denied tool, got %+v", got)
	}
	if calls := stub.Calls(); len(calls) != 0 {
		t.Errorf("upstream should not have been called on deny; got %v", calls)
	}
}

func TestDispatcher_ApprovalTimeoutShortCircuits(t *testing.T) {
	d, stub, _ := setupApprovalDispatcher(t)
	d.ApprovalTimeout = 50 * time.Millisecond
	_, err := d.CallTool(context.Background(), "pg__write_row", map[string]any{})
	if err == nil {
		t.Fatal("expected error on timed-out approval")
	}
	if calls := stub.Calls(); len(calls) != 0 {
		t.Errorf("upstream should not have been called on timeout: %v", calls)
	}
}

func TestDispatcher_NonSensitiveBypassesApprover(t *testing.T) {
	d, _, store := setupApprovalDispatcher(t)
	_, err := d.CallTool(context.Background(), "pg__query", map[string]any{})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	all, _ := store.List(context.Background(), approval.Filter{})
	if len(all) != 0 {
		t.Errorf("non-sensitive tool should not create approval: %v", all)
	}
}
