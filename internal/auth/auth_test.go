package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/tenant"
)

const testSecret = "super-secret-key"

func TestHS256_RoundtripSignVerify(t *testing.T) {
	v := &HS256Verifier{Secret: []byte(testSecret), Issuer: "kc", Audience: "gateway"}
	now := time.Now()
	tok, err := SignHS256([]byte(testSecret), Claims{
		Issuer:    "kc",
		Subject:   "u-1",
		Audience:  Audience{"gateway"},
		ExpiresAt: now.Add(5 * time.Minute).Unix(),
		Tenant:    "acme",
		Email:     "u@example.com",
	})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	c, err := v.Verify(tok)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if c.Subject != "u-1" || c.Tenant != "acme" || c.Email != "u@example.com" {
		t.Errorf("claims: %+v", c)
	}
}

func TestHS256_RejectsExpiredToken(t *testing.T) {
	v := &HS256Verifier{Secret: []byte(testSecret)}
	tok, _ := SignHS256([]byte(testSecret), Claims{
		Subject:   "u",
		ExpiresAt: time.Now().Add(-1 * time.Hour).Unix(),
	})
	_, err := v.Verify(tok)
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
	if !strings.Contains(err.Error(), "expired") {
		t.Errorf("error should mention expired: %v", err)
	}
}

func TestHS256_RejectsTampered(t *testing.T) {
	v := &HS256Verifier{Secret: []byte(testSecret)}
	tok, _ := SignHS256([]byte(testSecret), Claims{Subject: "u", ExpiresAt: time.Now().Add(time.Hour).Unix()})
	// Flip a bit in the payload (middle section).
	parts := strings.Split(tok, ".")
	if len(parts[1]) > 0 {
		bytes := []byte(parts[1])
		bytes[0] ^= 0x1
		parts[1] = string(bytes)
	}
	tampered := strings.Join(parts, ".")
	_, err := v.Verify(tampered)
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestHS256_RejectsWrongSecret(t *testing.T) {
	tok, _ := SignHS256([]byte("right"), Claims{Subject: "u", ExpiresAt: time.Now().Add(time.Hour).Unix()})
	v := &HS256Verifier{Secret: []byte("wrong")}
	_, err := v.Verify(tok)
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestHS256_IssuerAudienceEnforced(t *testing.T) {
	v := &HS256Verifier{Secret: []byte(testSecret), Issuer: "kc", Audience: "gateway"}
	tok, _ := SignHS256([]byte(testSecret), Claims{
		Subject:   "u",
		Issuer:    "other",
		Audience:  Audience{"gateway"},
		ExpiresAt: time.Now().Add(time.Hour).Unix(),
	})
	if _, err := v.Verify(tok); err == nil {
		t.Fatal("expected issuer mismatch refusal")
	}

	tok2, _ := SignHS256([]byte(testSecret), Claims{
		Subject:   "u",
		Issuer:    "kc",
		Audience:  Audience{"other-service"},
		ExpiresAt: time.Now().Add(time.Hour).Unix(),
	})
	if _, err := v.Verify(tok2); err == nil {
		t.Fatal("expected audience mismatch refusal")
	}
}

func TestHS256_TokenExchangeFlattensActor(t *testing.T) {
	v := &HS256Verifier{Secret: []byte(testSecret)}
	tok, _ := SignHS256([]byte(testSecret), Claims{
		Subject:   "agent-7",
		AgentName: "scout",
		ExpiresAt: time.Now().Add(time.Hour).Unix(),
		Tenant:    "acme",
		ActAs:     &ActorClaim{Subject: "user-42", Email: "real@example.com"},
	})
	mw := &Middleware{Verifier: v}
	called := false
	var capturedActor tenant.Actor
	h := mw.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		capturedActor = tenant.FromContext(r.Context())
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if !called {
		t.Fatal("inner handler not invoked")
	}
	if capturedActor.Agent.ID != "agent-7" || capturedActor.User.ID != "user-42" {
		t.Errorf("actor: %+v", capturedActor)
	}
}

func TestMiddleware_PassthroughWithoutCreds(t *testing.T) {
	mw := &Middleware{Verifier: &HS256Verifier{Secret: []byte(testSecret)}, RequireAuth: false}
	h := mw.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("expected 200 (no creds, no require), got %d", w.Code)
	}
}

func TestMiddleware_RequireRejectsAnonymous(t *testing.T) {
	mw := &Middleware{Verifier: &HS256Verifier{Secret: []byte(testSecret)}, RequireAuth: true}
	h := mw.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", w.Code)
	}
}

func TestMTLS_XFCCParsing(t *testing.T) {
	info, err := ParseForwardedClientCert(`By=spiffe://cluster.local/ns/default/sa/client;Hash=abc;Subject="CN=svc.example.com";URI=spiffe://cluster.local/ns/default/sa/client`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if info.SPIFFEID != "spiffe://cluster.local/ns/default/sa/client" {
		t.Errorf("spiffe: %q", info.SPIFFEID)
	}
	if info.Subject != "CN=svc.example.com" {
		t.Errorf("subject: %q", info.Subject)
	}
}

func TestMTLS_XFCCRejectsEmpty(t *testing.T) {
	if _, err := ParseForwardedClientCert(""); err == nil {
		t.Error("expected error for empty header")
	}
	if _, err := ParseForwardedClientCert("Hash=abc"); err == nil {
		t.Error("expected error when no Subject or URI=spiffe://")
	}
}

func TestMiddleware_MTLSPopulatesWorkload(t *testing.T) {
	mw := &Middleware{Verifier: &HS256Verifier{Secret: []byte(testSecret)}}
	var captured tenant.Actor
	h := mw.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured = tenant.FromContext(r.Context())
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set(XFCCHeader, `Subject="CN=svc";URI=spiffe://td/ns/x/sa/svc`)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if captured.Workload.SPIFFE != "spiffe://td/ns/x/sa/svc" {
		t.Errorf("workload SPIFFE not stamped: %+v", captured.Workload)
	}
}
