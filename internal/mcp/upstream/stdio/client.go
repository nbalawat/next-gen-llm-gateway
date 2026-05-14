// Package stdio implements an MCP client that talks to an upstream
// MCP server over stdio (newline-delimited JSON-RPC on subprocess
// stdin/stdout, stderr captured to logs).
//
// The Client is split from subprocess management to keep tests fast:
//   NewClient takes io.WriteCloser + io.Reader so io.Pipe pairs work
//   in unit tests. NewSubprocessClient is the production constructor
//   that os/exec.Cmd-wraps a real binary.
//
// Concurrency: a single goroutine reads from the upstream and
// dispatches responses to per-request waiters; concurrent calls are
// safe via the request-id correlation map.
package stdio

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/protocol"
)

// Client is a stdio-transport MCP client.
type Client struct {
	stdin    io.WriteCloser
	stdoutRC io.ReadCloser
	stdout   *bufio.Reader
	closer   io.Closer
	logger   *slog.Logger

	pendingMu sync.Mutex
	pending   map[string]chan *protocol.Message
	nextID    atomic.Int64

	// notifs receives all upstream-initiated messages (notifications +
	// requests like sampling/createMessage). Callers consume to forward.
	notifs chan *protocol.Message

	closedMu sync.Mutex
	closed   bool
}

// Config is constructor-side options.
type Config struct {
	Logger *slog.Logger
}

// NewClient wraps an existing pair of streams. stdout must be
// closable so the read loop can be torn down at shutdown. The optional
// closer is invoked on Close (used to clean up subprocess pipes).
func NewClient(stdin io.WriteCloser, stdout io.ReadCloser, closer io.Closer, cfg Config) *Client {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	c := &Client{
		stdin:    stdin,
		stdoutRC: stdout,
		stdout:   bufio.NewReader(stdout),
		closer:   closer,
		logger:   logger,
		pending:  map[string]chan *protocol.Message{},
		notifs:   make(chan *protocol.Message, 32),
	}
	go c.readLoop()
	return c
}

// SubprocessHandle holds an exec.Cmd plus its waitable lifecycle.
type SubprocessHandle struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdout  io.ReadCloser
	stderr  io.ReadCloser
}

// Close terminates the subprocess after closing stdin.
func (h *SubprocessHandle) Close() error {
	if h.stdin != nil {
		_ = h.stdin.Close()
	}
	if h.cmd != nil && h.cmd.Process != nil {
		_ = h.cmd.Process.Signal(nil) // no-op signal: returns nil if alive
		// Best-effort graceful kill after a short grace period.
		done := make(chan struct{})
		go func() { _ = h.cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = h.cmd.Process.Kill()
			<-done
		}
	}
	return nil
}

// NewSubprocessClient starts argv as a subprocess and wires its stdio
// into a Client.
func NewSubprocessClient(ctx context.Context, argv []string, env []string, cfg Config) (*Client, *SubprocessHandle, error) {
	if len(argv) == 0 {
		return nil, nil, errors.New("stdio: empty argv")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	if env != nil {
		cmd.Env = env
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("stdio: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("stdio: stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("stdio: stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("stdio: start: %w", err)
	}
	h := &SubprocessHandle{cmd: cmd, stdin: stdin, stdout: stdout, stderr: stderr}
	// Drain stderr to a logger so the subprocess can't hang on stderr fill.
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			if cfg.Logger != nil {
				cfg.Logger.Info("mcp-stderr", "line", sc.Text())
			}
		}
	}()
	c := NewClient(stdin, stdout, h, cfg)
	return c, h, nil
}

// Notifications returns the channel of upstream-initiated messages.
// Callers must consume; closed when the client is closed.
func (c *Client) Notifications() <-chan *protocol.Message { return c.notifs }

// Call sends a request and waits for the matching response (or ctx).
func (c *Client) Call(ctx context.Context, method string, params any) (*protocol.Message, error) {
	id := c.nextID.Add(1)
	idRaw, _ := json.Marshal(id)
	msg, err := protocol.NewRequest(idRaw, method, params)
	if err != nil {
		return nil, err
	}
	ch := make(chan *protocol.Message, 1)
	c.pendingMu.Lock()
	c.pending[string(idRaw)] = ch
	c.pendingMu.Unlock()
	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, string(idRaw))
		c.pendingMu.Unlock()
	}()

	if err := c.send(&msg); err != nil {
		return nil, fmt.Errorf("stdio: send: %w", err)
	}
	select {
	case reply := <-ch:
		return reply, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Notify sends a notification (no response expected).
func (c *Client) Notify(method string, params any) error {
	msg, err := protocol.NewNotification(method, params)
	if err != nil {
		return err
	}
	return c.send(&msg)
}

// SendResponse sends a JSON-RPC response (or error response) to a
// previously-received server-initiated request. Used by the sampling
// interceptor to reply to sampling/createMessage requests originated
// by the upstream MCP server.
func (c *Client) SendResponse(msg *protocol.Message) error {
	if msg == nil {
		return errors.New("stdio: nil message")
	}
	return c.send(msg)
}

func (c *Client) send(msg *protocol.Message) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.closedMu.Lock()
	defer c.closedMu.Unlock()
	if c.closed {
		return errors.New("stdio: client closed")
	}
	if _, err := c.stdin.Write(append(b, '\n')); err != nil {
		return err
	}
	return nil
}

// Close terminates the read loop and the underlying transport.
func (c *Client) Close() error {
	c.closedMu.Lock()
	if c.closed {
		c.closedMu.Unlock()
		return nil
	}
	c.closed = true
	c.closedMu.Unlock()

	if c.closer != nil {
		_ = c.closer.Close()
	}
	if c.stdin != nil {
		_ = c.stdin.Close()
	}
	if c.stdoutRC != nil {
		_ = c.stdoutRC.Close()
	}
	// Cancel any in-flight callers.
	c.pendingMu.Lock()
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.pendingMu.Unlock()
	return nil
}

func (c *Client) readLoop() {
	defer close(c.notifs)
	for {
		line, err := c.stdout.ReadBytes('\n')
		if len(line) > 0 {
			var msg protocol.Message
			if jerr := json.Unmarshal(line, &msg); jerr != nil {
				c.logger.Warn("stdio: parse line", "err", jerr, "line", string(line))
				continue
			}
			c.dispatch(&msg)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				c.logger.Warn("stdio: read loop ended", "err", err)
			}
			return
		}
	}
}

func (c *Client) dispatch(msg *protocol.Message) {
	if msg.IsResponse() && len(msg.ID) > 0 {
		c.pendingMu.Lock()
		ch, ok := c.pending[string(msg.ID)]
		if ok {
			delete(c.pending, string(msg.ID))
		}
		c.pendingMu.Unlock()
		if ok {
			ch <- msg
			return
		}
	}
	// Notifications and server-initiated requests (sampling, etc.)
	select {
	case c.notifs <- msg:
	default:
		c.logger.Warn("stdio: notifications channel full; dropping", "method", msg.Method)
	}
}

// High-level helpers for the MCP request methods used in v1.

func (c *Client) Initialize(ctx context.Context, params protocol.InitializeParams) (protocol.InitializeResult, error) {
	reply, err := c.Call(ctx, protocol.MethodInitialize, params)
	if err != nil {
		return protocol.InitializeResult{}, err
	}
	if reply.Error != nil {
		return protocol.InitializeResult{}, reply.Error
	}
	var out protocol.InitializeResult
	if err := json.Unmarshal(reply.Result, &out); err != nil {
		return protocol.InitializeResult{}, fmt.Errorf("stdio: initialize result: %w", err)
	}
	if err := c.Notify(protocol.MethodNotifyInitialized, nil); err != nil {
		return out, fmt.Errorf("stdio: notify initialized: %w", err)
	}
	return out, nil
}

func (c *Client) ListTools(ctx context.Context) (protocol.ToolsListResult, error) {
	reply, err := c.Call(ctx, protocol.MethodToolsList, struct{}{})
	if err != nil {
		return protocol.ToolsListResult{}, err
	}
	if reply.Error != nil {
		return protocol.ToolsListResult{}, reply.Error
	}
	var out protocol.ToolsListResult
	if err := json.Unmarshal(reply.Result, &out); err != nil {
		return protocol.ToolsListResult{}, err
	}
	return out, nil
}

func (c *Client) CallTool(ctx context.Context, name string, args map[string]any) (protocol.ToolCallResult, error) {
	reply, err := c.Call(ctx, protocol.MethodToolsCall, protocol.ToolCallParams{Name: name, Arguments: args})
	if err != nil {
		return protocol.ToolCallResult{}, err
	}
	if reply.Error != nil {
		return protocol.ToolCallResult{}, reply.Error
	}
	var out protocol.ToolCallResult
	if err := json.Unmarshal(reply.Result, &out); err != nil {
		return protocol.ToolCallResult{}, err
	}
	return out, nil
}
