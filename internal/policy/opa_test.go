package policy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/tenant"
)

// opaServer is a minimal stand-in that speaks OPA's wire format: it
// expects POST /v1/data/<pkg>/<rule> with {"input":...} and returns
// {"result": <value>}.
func opaServer(t *testing.T, h func(in Input) any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var env struct {
			Input Input `json:"input"`
		}
		_ = json.Unmarshal(body, &env)
		out := map[string]any{"result": h(env.Input)}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-OPA-Decision-ID", "dec-123")
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestDecide_ObjectResult(t *testing.T) {
	srv := opaServer(t, func(in Input) any {
		if in.Resource.Model == "tier-1" {
			return map[string]any{
				"allow":       true,
				"obligations": []string{"redact_pii"},
				"decision_id": "dec-X",
			}
		}
		return map[string]any{"allow": false, "reasons": []string{"unknown_model"}}
	})
	c := NewClient(Config{BaseURL: srv.URL})

	d, err := c.Decide(context.Background(), "gateway/llm", "admit", Input{
		Actor:    ActorInput{Tenant: "acme"},
		Resource: ResourceInput{Model: "tier-1"},
		Action:   "invoke",
	})
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if !d.Allow {
		t.Errorf("expected allow")
	}
	if len(d.Obligations) != 1 || d.Obligations[0] != "redact_pii" {
		t.Errorf("obligations: %v", d.Obligations)
	}
	if d.DecisionID != "dec-X" {
		t.Errorf("decision_id: %q", d.DecisionID)
	}
}

func TestDecide_BoolResult(t *testing.T) {
	srv := opaServer(t, func(_ Input) any { return true })
	c := NewClient(Config{BaseURL: srv.URL})
	d, err := c.Decide(context.Background(), "x", "y", Input{})
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if !d.Allow {
		t.Errorf("expected allow=true from bare bool")
	}
	if d.DecisionID != "dec-123" {
		t.Errorf("decision id from header: %q", d.DecisionID)
	}
}

func TestDecide_UndefinedDenies(t *testing.T) {
	srv := opaServer(t, func(_ Input) any { return nil })
	c := NewClient(Config{BaseURL: srv.URL})
	d, _ := c.Decide(context.Background(), "x", "y", Input{})
	if d.Allow {
		t.Error("undefined result should not allow")
	}
}

func TestDecide_HTTPErrorPropagates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`internal`))
	}))
	t.Cleanup(srv.Close)
	c := NewClient(Config{BaseURL: srv.URL})
	_, err := c.Decide(context.Background(), "x", "y", Input{})
	if err == nil {
		t.Fatal("expected error on 500")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("error should include status: %v", err)
	}
}

func TestDecide_CachedAvoidsSecondRequest(t *testing.T) {
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":true}`))
	}))
	t.Cleanup(srv.Close)
	c := NewClient(Config{BaseURL: srv.URL, CacheTTL: 10 * time.Second})

	in := Input{Actor: ActorInput{Tenant: "t"}, Resource: ResourceInput{Model: "m"}}
	for i := 0; i < 3; i++ {
		if _, err := c.Decide(context.Background(), "p", "r", in); err != nil {
			t.Fatalf("decide %d: %v", i, err)
		}
	}
	if atomic.LoadInt64(&hits) != 1 {
		t.Errorf("expected 1 upstream hit (cache hit twice), got %d", hits)
	}
}

func TestDecide_DecisionLogger(t *testing.T) {
	srv := opaServer(t, func(_ Input) any { return map[string]any{"allow": true} })

	var captured int
	c := NewClient(Config{
		BaseURL:        srv.URL,
		DecisionLogger: func(_ Decision, _ Input) { captured++ },
	})
	_, _ = c.Decide(context.Background(), "p", "r", Input{})
	_, _ = c.Decide(context.Background(), "p", "r", Input{Action: "different"})
	if captured != 2 {
		t.Errorf("decision logger called %d times, want 2", captured)
	}
}

func TestFromActor(t *testing.T) {
	a := tenant.Actor{
		Tenant:   "acme",
		Workload: tenant.Workload{ID: "svc"},
		User:     tenant.User{ID: "u"},
		Agent:    tenant.Agent{ID: "ag"},
	}
	got := FromActor(a)
	if got.Tenant != "acme" || got.Workload != "svc" || got.User != "u" || got.Agent != "ag" {
		t.Errorf("from actor: %+v", got)
	}
}
