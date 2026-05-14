// Package registry holds the gateway's catalog of upstream MCP
// servers, the tools each one advertises, and per-tenant overlays.
//
// In v1 the registry is in-memory and populated at gateway startup
// (operator declares upstreams; gateway initializes each one and
// caches its advertised tool list). A YAML-backed implementation will
// compose around this without changing the interface.
package registry

import (
	"errors"
	"sort"
	"sync"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/protocol"
)

// TransportKind is the wire format used to talk to the upstream server.
type TransportKind string

const (
	TransportStdio       TransportKind = "stdio"
	TransportStreamHTTP  TransportKind = "streamable_http"
	TransportSSE         TransportKind = "sse_legacy"
)

// UpstreamServer is one MCP server the gateway is configured to proxy.
type UpstreamServer struct {
	ID        string        // gateway-internal id, stable across restarts
	Transport TransportKind
	// Argv is for stdio transports (e.g. ["npx", "@modelcontextprotocol/server-postgres"]).
	Argv []string
	// Env vars to set on the subprocess.
	Env []string
	// URL is for HTTP/SSE transports.
	URL string
	// SensitiveTools marks tools that require approval before invocation.
	SensitiveTools map[string]bool
	// DryRunTarget routes invocations of this server's tools to the
	// named alternate server when the caller opts in.
	DryRunTarget string
}

// ToolEntry is a registered tool with its source server.
type ToolEntry struct {
	ServerID string
	Tool     protocol.Tool
	// QualifiedName is the gateway-visible name: "<server_id>__<tool_name>".
	QualifiedName string
	// Sensitive indicates this tool requires approval.
	Sensitive bool
}

// ErrNotFound is returned for misses.
var ErrNotFound = errors.New("registry: not found")

// Registry is the in-memory MCP registry.
type Registry struct {
	mu      sync.RWMutex
	servers map[string]UpstreamServer
	tools   map[string]ToolEntry // keyed by QualifiedName
}

// New returns an empty Registry.
func New() *Registry {
	return &Registry{
		servers: map[string]UpstreamServer{},
		tools:   map[string]ToolEntry{},
	}
}

// RegisterServer adds an upstream server. Idempotent.
func (r *Registry) RegisterServer(s UpstreamServer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.servers[s.ID] = s
}

// SetServerTools (re)publishes the tool list for a server. Called by
// the gateway at startup after Initialize+ListTools, and again on
// notifications/tools/list_changed.
func (r *Registry) SetServerTools(serverID string, tools []protocol.Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	srv, ok := r.servers[serverID]
	if !ok {
		return
	}
	// Drop existing tool entries for this server.
	for q, te := range r.tools {
		if te.ServerID == serverID {
			delete(r.tools, q)
		}
	}
	for _, t := range tools {
		qn := serverID + "__" + t.Name
		r.tools[qn] = ToolEntry{
			ServerID:      serverID,
			Tool:          t,
			QualifiedName: qn,
			Sensitive:     srv.SensitiveTools[t.Name],
		}
	}
}

// ListServers returns all registered upstream server ids in sorted order.
func (r *Registry) ListServers() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.servers))
	for id := range r.servers {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// GetServer returns the UpstreamServer record by id.
func (r *Registry) GetServer(id string) (UpstreamServer, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.servers[id]
	if !ok {
		return UpstreamServer{}, ErrNotFound
	}
	return s, nil
}

// ListTools returns all tools in stable order. The tool.Name on each
// entry's wire form is the QualifiedName (server-prefixed) so callers
// disambiguate across multiple upstreams.
func (r *Registry) ListTools() []ToolEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ToolEntry, 0, len(r.tools))
	for _, t := range r.tools {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].QualifiedName < out[j].QualifiedName })
	return out
}

// LookupTool resolves a QualifiedName to its entry.
func (r *Registry) LookupTool(qn string) (ToolEntry, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[qn]
	if !ok {
		return ToolEntry{}, ErrNotFound
	}
	return t, nil
}
