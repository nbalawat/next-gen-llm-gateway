// Package protocol defines the JSON-RPC 2.0 envelope and the MCP
// method-specific payload types used by both the ingress (server role)
// and the upstream clients (client role to backend MCP servers).
//
// We model only what the gateway uses in v1: lifecycle (initialize,
// initialized), tool listing/dispatch (tools/list, tools/call), and
// resource read+subscribe. Sampling, roots, prompts, and notifications
// are scaffolded for v2 but not exercised in tests yet.
package protocol

import (
	"encoding/json"
	"fmt"
)

// JSON-RPC version stamped on every envelope.
const JSONRPCVersion = "2.0"

// MCP protocol revision this implementation targets. Updated as the
// MCP spec advances; both client and server roles negotiate during
// initialize and reject mismatches.
const ProtocolVersion = "2025-06-18"

// ID is a JSON-RPC request id. Both ints and strings are legal; we
// pass through with json.RawMessage to avoid losing fidelity.
type ID = json.RawMessage

// Message is the generic JSON-RPC envelope. Exactly one of Result or
// Error is set on responses; Method is set on requests/notifications.
type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      ID              `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// IsRequest reports whether the message is a request or notification.
// Requests have an ID; notifications do not. Both have a Method.
func (m *Message) IsRequest() bool { return m.Method != "" && len(m.ID) > 0 }

// IsNotification reports whether the message is a notification.
func (m *Message) IsNotification() bool { return m.Method != "" && len(m.ID) == 0 }

// IsResponse reports whether the message is a response.
func (m *Message) IsResponse() bool { return m.Method == "" && (len(m.Result) > 0 || m.Error != nil) }

// Error is the JSON-RPC error object.
type Error struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *Error) Error() string { return fmt.Sprintf("rpc %d: %s", e.Code, e.Message) }

// Canonical JSON-RPC and MCP-defined error codes.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603

	// MCP-defined codes.
	CodeServerError = -32000
)

// Method names used by v1. Constants prevent typos.
const (
	MethodInitialize         = "initialize"
	MethodNotifyInitialized  = "notifications/initialized"
	MethodToolsList          = "tools/list"
	MethodToolsCall          = "tools/call"
	MethodResourcesList      = "resources/list"
	MethodResourcesRead      = "resources/read"
	MethodResourcesSubscribe = "resources/subscribe"
	MethodResourcesUpdated   = "notifications/resources/updated"
	MethodSamplingCreateMessage = "sampling/createMessage"
	MethodLoggingMessage     = "notifications/message"
	MethodShutdown           = "shutdown"
)

// InitializeParams is the client-to-server initialize payload.
type InitializeParams struct {
	ProtocolVersion string           `json:"protocolVersion"`
	Capabilities    ClientCapabilities `json:"capabilities"`
	ClientInfo      Implementation   `json:"clientInfo"`
}

// InitializeResult is the server's response to initialize.
type InitializeResult struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    ServerCapabilities `json:"capabilities"`
	ServerInfo      Implementation     `json:"serverInfo"`
	Instructions    string             `json:"instructions,omitempty"`
}

// Implementation is a name/version pair used for client/server identity.
type Implementation struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ServerCapabilities and ClientCapabilities mirror the MCP spec; only
// fields we honor are present.
type ServerCapabilities struct {
	Tools     *ToolsCapability     `json:"tools,omitempty"`
	Resources *ResourcesCapability `json:"resources,omitempty"`
	Prompts   *PromptsCapability   `json:"prompts,omitempty"`
	Logging   *struct{}            `json:"logging,omitempty"`
}

type ClientCapabilities struct {
	Sampling *struct{}     `json:"sampling,omitempty"`
	Roots    *RootsCapability `json:"roots,omitempty"`
}

type ToolsCapability struct {
	ListChanged bool `json:"listChanged,omitempty"`
}
type ResourcesCapability struct {
	Subscribe   bool `json:"subscribe,omitempty"`
	ListChanged bool `json:"listChanged,omitempty"`
}
type PromptsCapability struct {
	ListChanged bool `json:"listChanged,omitempty"`
}
type RootsCapability struct {
	ListChanged bool `json:"listChanged,omitempty"`
}

// Tool is a tool descriptor returned by tools/list.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema"`
}

// ToolsListResult is the tools/list response payload.
type ToolsListResult struct {
	Tools      []Tool `json:"tools"`
	NextCursor string `json:"nextCursor,omitempty"`
}

// ToolCallParams is the tools/call request payload.
type ToolCallParams struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments,omitempty"`
}

// ToolCallResult is the tools/call response payload.
type ToolCallResult struct {
	Content []ToolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// ToolContent is a single content block of a tool result. Only text
// and image kinds are supported in v1.
type ToolContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
}

// Resource is a resource descriptor returned by resources/list.
type Resource struct {
	URI         string `json:"uri"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

// ResourcesListResult is the resources/list response.
type ResourcesListResult struct {
	Resources  []Resource `json:"resources"`
	NextCursor string     `json:"nextCursor,omitempty"`
}

// ResourcesReadParams is the resources/read request.
type ResourcesReadParams struct {
	URI string `json:"uri"`
}

// ResourcesReadResult is the resources/read response.
type ResourcesReadResult struct {
	Contents []ResourceContent `json:"contents"`
}

// ResourceContent is one piece of a resources/read response.
type ResourceContent struct {
	URI      string `json:"uri"`
	MIMEType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

// NewRequest builds a request envelope.
func NewRequest(id ID, method string, params any) (Message, error) {
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return Message{}, err
		}
		raw = b
	}
	return Message{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Method:  method,
		Params:  raw,
	}, nil
}

// NewNotification builds a notification (no id).
func NewNotification(method string, params any) (Message, error) {
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return Message{}, err
		}
		raw = b
	}
	return Message{
		JSONRPC: JSONRPCVersion,
		Method:  method,
		Params:  raw,
	}, nil
}

// NewResultResponse builds a successful response.
func NewResultResponse(id ID, result any) (Message, error) {
	var raw json.RawMessage
	if result != nil {
		b, err := json.Marshal(result)
		if err != nil {
			return Message{}, err
		}
		raw = b
	} else {
		raw = json.RawMessage("{}")
	}
	return Message{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Result:  raw,
	}, nil
}

// NewErrorResponse builds an error response.
func NewErrorResponse(id ID, code int, message string, data any) Message {
	var raw json.RawMessage
	if data != nil {
		b, _ := json.Marshal(data)
		raw = b
	}
	return Message{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Error: &Error{
			Code:    code,
			Message: message,
			Data:    raw,
		},
	}
}
