package auth

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/tenant"
)

// XFCCHeader is the Envoy / Istio mTLS forwarded header.
const XFCCHeader = "X-Forwarded-Client-Cert"

// Middleware validates inbound credentials (Bearer JWT, mTLS, or both)
// and stamps the resulting Actor on the request context.
//
// Configuration is permissive by default for v1: requests that present
// neither a Bearer token nor an XFCC header pass through with an empty
// Actor (downstream policy decides whether to allow). Setting RequireAuth
// to true rejects unauthenticated requests with HTTP 401.
type Middleware struct {
	Verifier      Verifier
	RequireAuth   bool
	BearerPrefix  string // default "Bearer "
}

// Wrap installs the middleware around an http.Handler.
func (m *Middleware) Wrap(next http.Handler) http.Handler {
	prefix := m.BearerPrefix
	if prefix == "" {
		prefix = "Bearer "
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor, err := m.extractActor(r, prefix)
		if err != nil {
			writeAuthError(w, err)
			return
		}
		if m.RequireAuth && actor == (tenant.Actor{}) {
			writeAuthError(w, ErrInvalidToken)
			return
		}
		r = r.WithContext(tenant.WithActor(r.Context(), actor))
		next.ServeHTTP(w, r)
	})
}

func (m *Middleware) extractActor(r *http.Request, prefix string) (tenant.Actor, error) {
	actor := tenant.Actor{}

	// 1. JWT Bearer.
	if hdr := r.Header.Get("Authorization"); strings.HasPrefix(hdr, prefix) {
		if m.Verifier == nil {
			return actor, ErrInvalidToken
		}
		token := strings.TrimSpace(strings.TrimPrefix(hdr, prefix))
		claims, err := m.Verifier.Verify(token)
		if err != nil {
			return actor, err
		}
		actor.Tenant = tenant.ID(claims.Tenant)
		actor.User = tenant.User{ID: claims.Subject, Email: claims.Email}
		if claims.AgentID != "" {
			actor.Agent = tenant.Agent{ID: claims.AgentID, Name: claims.AgentName}
		}
		// RFC 8693 token exchange: when ActAs is present, the principal
		// is the agent (sub) acting on behalf of the user (act.sub).
		if claims.ActAs != nil {
			actor.Agent = tenant.Agent{ID: claims.Subject, Name: claims.AgentName}
			actor.User = tenant.User{ID: claims.ActAs.Subject, Email: claims.ActAs.Email}
		}
	}

	// 2. mTLS via XFCC header.
	if hdr := r.Header.Get(XFCCHeader); hdr != "" {
		info, err := ParseForwardedClientCert(hdr)
		if err == nil {
			actor.Workload = tenant.Workload{ID: info.Subject, SPIFFE: info.SPIFFEID}
		}
	}

	// 3. Direct TLS client cert (if Go server is terminating mTLS).
	if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
		cert := r.TLS.PeerCertificates[0]
		actor.Workload.ID = cert.Subject.String()
		for _, u := range cert.URIs {
			if u.Scheme == "spiffe" {
				actor.Workload.SPIFFE = u.String()
				break
			}
		}
	}

	return actor, nil
}

func writeAuthError(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{"type": "unauthorized", "message": err.Error()},
	})
	_, _ = w.Write(body)
}
