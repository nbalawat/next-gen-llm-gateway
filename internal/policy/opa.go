// Package policy implements a thin client for the OPA REST Decision
// API. OPA itself runs as a sidecar process (in the docker-compose
// stack) and serves authoritative decisions from Rego policies. The
// gateway calls this client at every policy boundary (LLM admit, MCP
// tool dispatch, sensitive-tool approval gate).
//
// The decision input schema is stable across call sites and is
// documented in /policy/<rego files>.
package policy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/tenant"
)

// Decision is the structured result of a policy evaluation.
type Decision struct {
	Allow   bool     `json:"allow"`
	Reasons []string `json:"reasons,omitempty"`
	// Obligations are post-conditions the gateway must enforce when
	// allow is true (e.g. "redact_pii", "require_approval", "log_only").
	Obligations []string `json:"obligations,omitempty"`
	// DecisionID is OPA's ID for this decision, used to correlate with
	// OPA's decision log.
	DecisionID string `json:"decision_id,omitempty"`
}

// Input is the canonical input the gateway sends to OPA. Specific
// decision points populate the relevant fields and leave others zero.
type Input struct {
	Actor    ActorInput    `json:"actor"`
	Resource ResourceInput `json:"resource"`
	Action   string        `json:"action"`
}

type ActorInput struct {
	Tenant   string `json:"tenant"`
	Workload string `json:"workload,omitempty"`
	User     string `json:"user,omitempty"`
	Agent    string `json:"agent,omitempty"`
}

type ResourceInput struct {
	// Route is the ingress path, e.g. "/v1/messages".
	Route string `json:"route,omitempty"`
	// Model alias for LLM admit decisions.
	Model string `json:"model,omitempty"`
	// MCP tool dispatch resource fields.
	ServerID string         `json:"server_id,omitempty"`
	Tool     string         `json:"tool,omitempty"`
	Params   map[string]any `json:"params,omitempty"`
	// Capabilities a request requires (LLM admit).
	Capabilities []string `json:"capabilities,omitempty"`
}

// FromActor populates ActorInput from a tenant.Actor.
func FromActor(a tenant.Actor) ActorInput {
	return ActorInput{
		Tenant:   string(a.Tenant),
		Workload: a.Workload.ID,
		User:     a.User.ID,
		Agent:    a.Agent.ID,
	}
}

// Client talks to OPA's HTTP Data API.
type Client struct {
	baseURL    string
	httpClient *http.Client
	cache      *decisionCache
	logger     func(Decision, Input)
}

// Config holds Client configuration.
type Config struct {
	// BaseURL of the OPA Data API root (default "http://localhost:8181").
	BaseURL string
	// HTTPClient defaults to one with a 5s timeout.
	HTTPClient *http.Client
	// CacheTTL caches decision results by input hash. Zero disables caching.
	CacheTTL time.Duration
	// DecisionLogger receives every decision for forwarding to audit.
	DecisionLogger func(Decision, Input)
}

// NewClient builds a Client.
func NewClient(cfg Config) *Client {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "http://localhost:8181"
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	}
	c := &Client{
		baseURL:    strings.TrimRight(cfg.BaseURL, "/"),
		httpClient: cfg.HTTPClient,
		logger:     cfg.DecisionLogger,
	}
	if cfg.CacheTTL > 0 {
		c.cache = newDecisionCache(cfg.CacheTTL)
	}
	return c
}

// Decide evaluates the rule at <pkg>/<rule> with the given input.
// pkg should be a slash-separated path like "gateway/llm/admit".
//
// OPA's response shape is {"result": {...}}; this client expects the
// result to be a Decision-shaped object. Policies that return a bare
// boolean are wrapped into {"allow": <bool>} by this client.
func (c *Client) Decide(ctx context.Context, pkg, rule string, in Input) (Decision, error) {
	cacheKey := ""
	if c.cache != nil {
		cacheKey = cacheKeyOf(pkg, rule, in)
		if d, ok := c.cache.get(cacheKey); ok {
			c.notify(d, in)
			return d, nil
		}
	}

	body, err := json.Marshal(map[string]any{"input": in})
	if err != nil {
		return Decision{}, fmt.Errorf("policy: marshal input: %w", err)
	}
	url := fmt.Sprintf("%s/v1/data/%s/%s", c.baseURL, pkg, rule)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return Decision{}, fmt.Errorf("policy: new request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return Decision{}, fmt.Errorf("policy: http: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return Decision{}, fmt.Errorf("policy: opa returned %d: %s", resp.StatusCode, raw)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return Decision{}, fmt.Errorf("policy: read body: %w", err)
	}
	d, err := decodeOPAResult(raw)
	if err != nil {
		return Decision{}, err
	}
	if d.DecisionID == "" {
		d.DecisionID = resp.Header.Get("X-OPA-Decision-ID")
	}
	if c.cache != nil {
		c.cache.set(cacheKey, d)
	}
	c.notify(d, in)
	return d, nil
}

func (c *Client) notify(d Decision, in Input) {
	if c.logger != nil {
		c.logger(d, in)
	}
}

// decodeOPAResult parses the OPA `{"result": ...}` envelope into a Decision.
func decodeOPAResult(body []byte) (Decision, error) {
	var env struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return Decision{}, fmt.Errorf("policy: parse opa response: %w", err)
	}
	if len(env.Result) == 0 || string(env.Result) == "null" {
		return Decision{Allow: false, Reasons: []string{"undefined"}}, nil
	}
	// result can be a boolean or a Decision-shaped object.
	switch env.Result[0] {
	case 't', 'f':
		var b bool
		if err := json.Unmarshal(env.Result, &b); err != nil {
			return Decision{}, fmt.Errorf("policy: parse bool result: %w", err)
		}
		return Decision{Allow: b}, nil
	case '{':
		var d Decision
		if err := json.Unmarshal(env.Result, &d); err != nil {
			return Decision{}, fmt.Errorf("policy: parse object result: %w", err)
		}
		return d, nil
	}
	return Decision{}, errors.New("policy: opa result must be boolean or object")
}

// cacheKeyOf produces a stable cache key from input. We hash via JSON
// (stable since Input is a typed struct).
func cacheKeyOf(pkg, rule string, in Input) string {
	b, _ := json.Marshal(in)
	return pkg + "/" + rule + "|" + string(b)
}

// decisionCache is a simple TTL cache for OPA decisions.
type decisionCache struct {
	mu    sync.Mutex
	ttl   time.Duration
	items map[string]cacheEntry
}

type cacheEntry struct {
	d  Decision
	at time.Time
}

func newDecisionCache(ttl time.Duration) *decisionCache {
	return &decisionCache{ttl: ttl, items: map[string]cacheEntry{}}
}

func (c *decisionCache) get(k string) (Decision, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[k]
	if !ok || time.Since(e.at) > c.ttl {
		return Decision{}, false
	}
	return e.d, true
}

func (c *decisionCache) set(k string, d Decision) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items[k] = cacheEntry{d: d, at: time.Now()}
}
