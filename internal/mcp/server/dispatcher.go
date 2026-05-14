// Package server implements the MCP Streamable HTTP ingress: it
// accepts JSON-RPC messages from MCP clients, dispatches them to the
// registered upstream servers via the configured transport, and
// returns the responses.
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/approval"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/protocol"
	mcpreg "github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/registry"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/upstream/stdio"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/tenant"
)

// UpstreamClient is the minimal interface the dispatcher needs.
// internal/mcp/upstream/stdio.Client satisfies it; future HTTP/SSE
// upstreams will implement the same shape.
type UpstreamClient interface {
	Initialize(ctx context.Context, params protocol.InitializeParams) (protocol.InitializeResult, error)
	ListTools(ctx context.Context) (protocol.ToolsListResult, error)
	CallTool(ctx context.Context, name string, args map[string]any) (protocol.ToolCallResult, error)
	Close() error
}

// Dispatcher routes inbound MCP requests to the registered upstreams.
type Dispatcher struct {
	Registry *mcpreg.Registry
	// Clients maps a registered server id to an opened upstream client.
	// The gateway populates this at startup (one client per upstream).
	Clients map[string]UpstreamClient
	// Approver, when non-nil, intercepts calls to tools marked Sensitive
	// in the registry. The dispatcher submits a pending approval and
	// blocks until decided or timed out.
	Approver approval.Store
	// ApprovalTimeout caps how long Wait blocks before classifying the
	// request as expired and denying. Defaults to 5 minutes.
	ApprovalTimeout time.Duration
}

// NewDispatcher returns a Dispatcher.
func NewDispatcher(reg *mcpreg.Registry) *Dispatcher {
	return &Dispatcher{Registry: reg, Clients: map[string]UpstreamClient{}}
}

func (d *Dispatcher) approvalTimeout() time.Duration {
	if d.ApprovalTimeout > 0 {
		return d.ApprovalTimeout
	}
	return 5 * time.Minute
}

// Bootstrap initializes every registered upstream and refreshes its
// tool list in the registry. Errors from individual upstreams are
// collected and returned aggregated; partial success is the default
// (a bad upstream should not block the whole gateway).
func (d *Dispatcher) Bootstrap(ctx context.Context, gatewayInfo protocol.Implementation) error {
	var errs []error
	for _, id := range d.Registry.ListServers() {
		srv, _ := d.Registry.GetServer(id)
		c, ok := d.Clients[id]
		if !ok {
			errs = append(errs, fmt.Errorf("dispatcher: no client for server %q (transport=%s)", id, srv.Transport))
			continue
		}
		init, err := c.Initialize(ctx, protocol.InitializeParams{
			ProtocolVersion: protocol.ProtocolVersion,
			ClientInfo:      gatewayInfo,
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("dispatcher: initialize %q: %w", id, err))
			continue
		}
		_ = init // currently no use for the upstream's server info
		tools, err := c.ListTools(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("dispatcher: list tools %q: %w", id, err))
			continue
		}
		d.Registry.SetServerTools(id, tools.Tools)
	}
	return errors.Join(errs...)
}

// ListAllTools returns the union of tools from all upstreams, each
// prefixed with its server id (e.g. "pg__query").
func (d *Dispatcher) ListAllTools() []protocol.Tool {
	entries := d.Registry.ListTools()
	out := make([]protocol.Tool, 0, len(entries))
	for _, e := range entries {
		t := e.Tool
		t.Name = e.QualifiedName
		out = append(out, t)
	}
	return out
}

// CallTool dispatches a tools/call by qualified name to the right
// upstream. If the resolved tool is flagged sensitive in the registry
// and an Approver is configured, the call is suspended until a
// decision is recorded (or the approval timeout fires).
func (d *Dispatcher) CallTool(ctx context.Context, qualifiedName string, args map[string]any) (protocol.ToolCallResult, error) {
	entry, err := d.Registry.LookupTool(qualifiedName)
	if err != nil {
		return protocol.ToolCallResult{}, fmt.Errorf("dispatcher: %w (tool=%q)", err, qualifiedName)
	}
	client, ok := d.Clients[entry.ServerID]
	if !ok {
		return protocol.ToolCallResult{}, fmt.Errorf("dispatcher: no client for server %q", entry.ServerID)
	}

	if entry.Sensitive && d.Approver != nil {
		actor := tenant.FromContext(ctx)
		reqID, err := generateApprovalID()
		if err != nil {
			return protocol.ToolCallResult{}, fmt.Errorf("dispatcher: id: %w", err)
		}
		now := time.Now().UTC()
		if err := d.Approver.Create(ctx, approval.Request{
			ID:        reqID,
			Tenant:    string(actor.Tenant),
			Actor:     actor,
			ServerID:  entry.ServerID,
			Tool:      entry.Tool.Name,
			Args:      args,
			CreatedAt: now,
			ExpiresAt: now.Add(d.approvalTimeout()),
		}); err != nil {
			return protocol.ToolCallResult{}, fmt.Errorf("dispatcher: submit approval: %w", err)
		}
		waitCtx, cancel := context.WithTimeout(ctx, d.approvalTimeout())
		defer cancel()
		decided, err := d.Approver.Wait(waitCtx, reqID)
		if err != nil {
			return protocol.ToolCallResult{
				Content: []protocol.ToolContent{{Type: "text", Text: "approval timed out"}},
				IsError: true,
			}, fmt.Errorf("dispatcher: approval wait: %w", err)
		}
		if decided.Decision != approval.DecisionAllow {
			reason := decided.Reason
			if reason == "" {
				reason = string(decided.Decision)
			}
			return protocol.ToolCallResult{
				Content: []protocol.ToolContent{{Type: "text", Text: "tool call denied by approver: " + reason}},
				IsError: true,
			}, nil
		}
	}

	return client.CallTool(ctx, entry.Tool.Name, args)
}

func generateApprovalID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "appr_" + hex.EncodeToString(b[:]), nil
}

// CloseAll closes every upstream client. Errors are aggregated.
func (d *Dispatcher) CloseAll() error {
	var errs []error
	for id, c := range d.Clients {
		if err := c.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close %q: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// Compile-time assertion: stdio.Client satisfies UpstreamClient.
var _ UpstreamClient = (*stdio.Client)(nil)
