// Package tenant defines tenant and actor types that travel with every
// request through the gateway. The three-tuple actor (workload, user,
// agent) is consulted by policy, audit, quotas, and observability.
//
// This package intentionally has no external dependencies so it can be
// imported by every layer.
package tenant

import "context"

// ID is an opaque tenant identifier.
type ID string

// Workload identifies the calling service (mTLS subject / SPIFFE id).
// Empty when the request did not come from a first-party service.
type Workload struct {
	ID   string
	SPIFFE string
}

// User identifies an end-user (OIDC subject from a browser/partner session).
// Empty when the call is purely service-to-service with no human in the loop.
type User struct {
	ID    string
	Email string
}

// Agent identifies an autonomous agent acting on behalf of a user.
// Issued via RFC 8693 token exchange so the audit trail can distinguish
// "agent X acting for user Y" from "user Y directly".
type Agent struct {
	ID   string
	Name string
}

// Actor is the three-tuple identity that all middleware consumes.
type Actor struct {
	Tenant   ID
	Workload Workload
	User     User
	Agent    Agent
}

type contextKey struct{}

// WithActor returns a context carrying actor.
func WithActor(ctx context.Context, a Actor) context.Context {
	return context.WithValue(ctx, contextKey{}, a)
}

// FromContext returns the actor stamped on ctx, or the zero value.
func FromContext(ctx context.Context) Actor {
	a, _ := ctx.Value(contextKey{}).(Actor)
	return a
}
