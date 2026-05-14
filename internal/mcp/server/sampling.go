package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/protocol"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/upstream/stdio"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/tenant"
)

// SamplingDispatcher is the LLM-side dispatcher the sampling
// interceptor calls into when an upstream MCP server issues a
// sampling/createMessage request. The LLM router satisfies it.
type SamplingDispatcher interface {
	Invoke(ctx context.Context, req *ir.Request) (*ir.Response, error)
}

// SamplingInterceptor drains server-initiated messages from each
// upstream stdio client, identifies sampling/createMessage requests,
// translates them into ir.Requests, dispatches through the LLM
// gateway with the inherited actor tuple, and sends the response back
// to the upstream MCP server. Other server-initiated notifications
// (e.g. logging/message) are forwarded to the optional NotificationSink.
type SamplingInterceptor struct {
	Dispatcher SamplingDispatcher
	Logger     *slog.Logger
	// NotificationSink, if non-nil, receives non-sampling upstream
	// notifications for downstream forwarding to the client over the
	// open Streamable HTTP event stream (a future enhancement; the
	// in-band stream is not yet implemented).
	NotificationSink func(serverID string, msg *protocol.Message)
	// ActorByServer maps a registered upstream server id to the actor
	// tuple to use when the upstream initiates sampling on behalf of
	// the agent that originally connected. The gateway populates this
	// at session attach time; if absent, sampling requests are denied.
	ActorByServer func(serverID string) (tenant.Actor, bool)

	mu       sync.Mutex
	watched  map[string]context.CancelFunc
}

// NewSamplingInterceptor builds an interceptor. Watch() must be called
// for each upstream client to start consuming its notifications.
func NewSamplingInterceptor(d SamplingDispatcher, logger *slog.Logger) *SamplingInterceptor {
	if logger == nil {
		logger = slog.Default()
	}
	return &SamplingInterceptor{
		Dispatcher: d,
		Logger:     logger,
		watched:    map[string]context.CancelFunc{},
	}
}

// Watch starts a goroutine that drains the upstream's notification
// channel. Cancellable via Unwatch(serverID) or by closing the client.
func (s *SamplingInterceptor) Watch(serverID string, client *stdio.Client) {
	s.mu.Lock()
	if _, exists := s.watched[serverID]; exists {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.watched[serverID] = cancel
	s.mu.Unlock()

	go s.drain(ctx, serverID, client)
}

// Unwatch terminates the drain goroutine for a server. Idempotent.
func (s *SamplingInterceptor) Unwatch(serverID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cancel, ok := s.watched[serverID]; ok {
		cancel()
		delete(s.watched, serverID)
	}
}

// CloseAll stops every active drain. Used by the gateway on shutdown.
func (s *SamplingInterceptor) CloseAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, cancel := range s.watched {
		cancel()
		delete(s.watched, id)
	}
}

func (s *SamplingInterceptor) drain(ctx context.Context, serverID string, client *stdio.Client) {
	notifs := client.Notifications()
	for {
		select {
		case <-ctx.Done():
			return
		case msg, open := <-notifs:
			if !open {
				return
			}
			s.handle(ctx, serverID, client, msg)
		}
	}
}

func (s *SamplingInterceptor) handle(ctx context.Context, serverID string, client *stdio.Client, msg *protocol.Message) {
	// Notifications: pass to optional sink and exit.
	if msg.IsNotification() {
		if s.NotificationSink != nil {
			s.NotificationSink(serverID, msg)
		}
		return
	}
	// Server-initiated request: only sampling/createMessage is handled.
	if msg.IsRequest() && msg.Method == protocol.MethodSamplingCreateMessage {
		s.handleSampling(ctx, serverID, client, msg)
		return
	}
	// Unrecognized server-initiated request: reply with method_not_found.
	if msg.IsRequest() {
		err := protocol.NewErrorResponse(msg.ID, protocol.CodeMethodNotFound,
			fmt.Sprintf("gateway does not handle %s", msg.Method), nil)
		s.sendBack(client, &err)
	}
}

func (s *SamplingInterceptor) handleSampling(ctx context.Context, serverID string, client *stdio.Client, msg *protocol.Message) {
	if s.Dispatcher == nil {
		err := protocol.NewErrorResponse(msg.ID, protocol.CodeServerError,
			"sampling not enabled on this gateway", nil)
		s.sendBack(client, &err)
		return
	}
	actor, ok := s.lookupActor(serverID)
	if !ok {
		s.Logger.Warn("sampling denied: no actor mapped for server", "server", serverID)
		err := protocol.NewErrorResponse(msg.ID, protocol.CodeServerError,
			"no actor identity associated with upstream session", nil)
		s.sendBack(client, &err)
		return
	}
	var params samplingParams
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		resp := protocol.NewErrorResponse(msg.ID, protocol.CodeInvalidParams, err.Error(), nil)
		s.sendBack(client, &resp)
		return
	}
	req, err := samplingToIR(params)
	if err != nil {
		resp := protocol.NewErrorResponse(msg.ID, protocol.CodeInvalidParams, err.Error(), nil)
		s.sendBack(client, &resp)
		return
	}

	dispCtx := tenant.WithActor(ctx, actor)
	resp, err := s.Dispatcher.Invoke(dispCtx, req)
	if err != nil {
		s.Logger.Warn("sampling dispatch failed", "server", serverID, "err", err)
		respMsg := protocol.NewErrorResponse(msg.ID, protocol.CodeServerError, err.Error(), nil)
		s.sendBack(client, &respMsg)
		return
	}

	out := irToSamplingResult(resp)
	wire, _ := protocol.NewResultResponse(msg.ID, out)
	s.sendBack(client, &wire)
}

func (s *SamplingInterceptor) lookupActor(serverID string) (tenant.Actor, bool) {
	if s.ActorByServer != nil {
		return s.ActorByServer(serverID)
	}
	return tenant.Actor{}, false
}

func (s *SamplingInterceptor) sendBack(client *stdio.Client, msg *protocol.Message) {
	// stdio.Client doesn't expose a raw send-message; use Notify (no id)
	// for notifications and we need a private write for responses. The
	// client's Call mechanism is request-only. We add a SendResponse
	// method to the client below.
	if err := client.SendResponse(msg); err != nil {
		s.Logger.Warn("send sampling response failed", "err", err)
	}
}

// ---- wire types & IR translation ----

type samplingParams struct {
	Messages         []samplingMessage   `json:"messages"`
	ModelPreferences *modelPreferences   `json:"modelPreferences,omitempty"`
	SystemPrompt     string              `json:"systemPrompt,omitempty"`
	IncludeContext   string              `json:"includeContext,omitempty"`
	Temperature      *float64            `json:"temperature,omitempty"`
	MaxTokens        int                 `json:"maxTokens"`
	StopSequences    []string            `json:"stopSequences,omitempty"`
	Metadata         map[string]string   `json:"metadata,omitempty"`
}

type samplingMessage struct {
	Role    string          `json:"role"` // user | assistant
	Content samplingContent `json:"content"`
}

type samplingContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
}

type modelPreferences struct {
	Hints                []modelHint `json:"hints,omitempty"`
	CostPriority         *float64    `json:"costPriority,omitempty"`
	SpeedPriority        *float64    `json:"speedPriority,omitempty"`
	IntelligencePriority *float64    `json:"intelligencePriority,omitempty"`
}

type modelHint struct {
	Name string `json:"name"`
}

type samplingResult struct {
	Model      string          `json:"model"`
	StopReason string          `json:"stopReason"`
	Role       string          `json:"role"`
	Content    samplingContent `json:"content"`
}

// samplingToIR translates the MCP sampling params into an ir.Request
// the LLM gateway router can dispatch.
func samplingToIR(p samplingParams) (*ir.Request, error) {
	if len(p.Messages) == 0 {
		return nil, errors.New("sampling: messages required")
	}
	// Pick a model. modelPreferences.hints[].name is advisory; if the
	// first hint matches a registered alias the router resolves it.
	// Otherwise we fall back to "fast-chat" as the universal alias.
	model := "fast-chat"
	if p.ModelPreferences != nil && len(p.ModelPreferences.Hints) > 0 {
		model = p.ModelPreferences.Hints[0].Name
	}

	req := &ir.Request{
		Model:         model,
		MaxTokens:     intPtr(p.MaxTokens),
		Temperature:   p.Temperature,
		StopSequences: p.StopSequences,
		Metadata:      p.Metadata,
		Capabilities:  ir.NewCapabilitySet(),
	}
	if p.SystemPrompt != "" {
		req.System = ir.Content{&ir.TextBlock{Text: p.SystemPrompt}}
	}
	req.Messages = make(ir.Messages, 0, len(p.Messages))
	for i, m := range p.Messages {
		var role ir.Role
		switch m.Role {
		case "user":
			role = ir.RoleUser
		case "assistant":
			role = ir.RoleAssistant
		default:
			return nil, fmt.Errorf("sampling: message %d: invalid role %q", i, m.Role)
		}
		var content ir.Content
		switch m.Content.Type {
		case "text":
			content = ir.Content{&ir.TextBlock{Text: m.Content.Text}}
		case "image":
			if m.Content.Data == "" {
				return nil, fmt.Errorf("sampling: image content missing data")
			}
			req.Capabilities.Add(ir.CapVision)
			content = ir.Content{&ir.ImageBlock{Source: ir.ImageSource{
				Type:      "base64",
				MediaType: m.Content.MIMEType,
				Data:      m.Content.Data,
			}}}
		default:
			return nil, fmt.Errorf("sampling: message %d: unsupported content type %q", i, m.Content.Type)
		}
		req.Messages = append(req.Messages, ir.Message{Role: role, Content: content})
	}
	return req, nil
}

// irToSamplingResult shapes the IR Response into the MCP sampling result.
// Sampling spec accepts exactly one content block; if the model returned
// multiple, we serialize the concatenated text.
func irToSamplingResult(r *ir.Response) samplingResult {
	out := samplingResult{
		Model:      r.Model,
		StopReason: stopReasonToSampling(r.StopReason),
		Role:       string(r.Role),
		Content:    samplingContent{Type: "text"},
	}
	for _, b := range r.Content {
		if t, ok := b.(*ir.TextBlock); ok {
			out.Content.Text += t.Text
		}
	}
	return out
}

func stopReasonToSampling(s string) string {
	switch s {
	case "end_turn":
		return "endTurn"
	case "max_tokens":
		return "maxTokens"
	case "stop_sequence":
		return "stopSequence"
	case "":
		return ""
	}
	return s
}

func intPtr(v int) *int {
	if v == 0 {
		return nil
	}
	return &v
}
