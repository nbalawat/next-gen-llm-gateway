package tenant

import (
	"context"
	"testing"
)

func TestActor_ContextRoundtrip(t *testing.T) {
	a := Actor{
		Tenant:   "acme",
		Workload: Workload{ID: "svc-1"},
		User:     User{ID: "u-42", Email: "x@y.z"},
		Agent:    Agent{ID: "agent-7", Name: "scout"},
	}
	ctx := WithActor(context.Background(), a)
	got := FromContext(ctx)
	if got != a {
		t.Fatalf("actor round-trip lost data:\n got: %+v\nwant: %+v", got, a)
	}
}

func TestActor_EmptyWhenAbsent(t *testing.T) {
	got := FromContext(context.Background())
	if got != (Actor{}) {
		t.Fatalf("expected zero actor, got %+v", got)
	}
}
