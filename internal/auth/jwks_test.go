package auth

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptoRand "crypto/rand"
	"crypto/rsa"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// jwksServer is an httptest.Server that serves a real JWKS document.
// Tests sign tokens with the matching private keys and submit them to
// the verifier, which fetches the JWKS over real HTTP.
type jwksServer struct {
	srv       *httptest.Server
	fetches   int64
	keys      []jwksKey
}

func (j *jwksServer) URL() string  { return j.srv.URL }
func (j *jwksServer) Close()        { j.srv.Close() }
func (j *jwksServer) Fetches() int  { return int(atomic.LoadInt64(&j.fetches)) }

func newJWKSServer(t *testing.T, keys []jwksKey) *jwksServer {
	t.Helper()
	js := &jwksServer{keys: keys}
	js.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&js.fetches, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(MarshalJWKSDocument(js.keys))
	}))
	t.Cleanup(js.Close)
	return js
}

func TestJWKS_RS256_RoundTrip(t *testing.T) {
	priv, err := rsa.GenerateKey(cryptoRand.Reader, 2048)
	if err != nil {
		t.Fatalf("genkey: %v", err)
	}
	jwk := JWKFromRSA(&priv.PublicKey, "kid-1")
	js := newJWKSServer(t, []jwksKey{jwk})

	v, err := NewJWKSVerifier(JWKSConfig{URL: js.URL(), Issuer: "kc", Audience: "gw"})
	if err != nil {
		t.Fatalf("new verifier: %v", err)
	}

	tok, err := SignRS256(priv, "kid-1", Claims{
		Subject:   "u-1",
		Issuer:    "kc",
		Audience:  Audience{"gw"},
		ExpiresAt: time.Now().Add(time.Hour).Unix(),
		Tenant:    "acme",
	})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	c, err := v.Verify(tok)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if c.Subject != "u-1" || c.Tenant != "acme" {
		t.Errorf("claims: %+v", c)
	}
}

func TestJWKS_ES256_RoundTrip(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), cryptoRand.Reader)
	if err != nil {
		t.Fatalf("genkey: %v", err)
	}
	jwk := JWKFromECDSA(&priv.PublicKey, "kid-ec")
	js := newJWKSServer(t, []jwksKey{jwk})

	v, _ := NewJWKSVerifier(JWKSConfig{URL: js.URL()})
	tok, err := SignES256(priv, "kid-ec", Claims{
		Subject:   "u-ec",
		ExpiresAt: time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	c, err := v.Verify(tok)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if c.Subject != "u-ec" {
		t.Errorf("subject: %q", c.Subject)
	}
}

func TestJWKS_RejectsTampered(t *testing.T) {
	priv, _ := rsa.GenerateKey(cryptoRand.Reader, 2048)
	jwk := JWKFromRSA(&priv.PublicKey, "kid-1")
	js := newJWKSServer(t, []jwksKey{jwk})
	v, _ := NewJWKSVerifier(JWKSConfig{URL: js.URL()})

	tok, _ := SignRS256(priv, "kid-1", Claims{
		Subject:   "u",
		ExpiresAt: time.Now().Add(time.Hour).Unix(),
	})
	parts := strings.Split(tok, ".")
	// Flip a bit in the payload.
	pl := []byte(parts[1])
	pl[0] ^= 0x1
	parts[1] = string(pl)
	tampered := strings.Join(parts, ".")
	_, err := v.Verify(tampered)
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestJWKS_RejectsExpired(t *testing.T) {
	priv, _ := rsa.GenerateKey(cryptoRand.Reader, 2048)
	jwk := JWKFromRSA(&priv.PublicKey, "kid-1")
	js := newJWKSServer(t, []jwksKey{jwk})
	v, _ := NewJWKSVerifier(JWKSConfig{URL: js.URL()})

	tok, _ := SignRS256(priv, "kid-1", Claims{
		Subject:   "u",
		ExpiresAt: time.Now().Add(-time.Hour).Unix(),
	})
	_, err := v.Verify(tok)
	if !errors.Is(err, ErrInvalidToken) || !strings.Contains(err.Error(), "expired") {
		t.Errorf("expected expired error, got %v", err)
	}
}

func TestJWKS_KidMissingTriggersRefreshAndStillFails(t *testing.T) {
	priv, _ := rsa.GenerateKey(cryptoRand.Reader, 2048)
	priv2, _ := rsa.GenerateKey(cryptoRand.Reader, 2048)
	jwk := JWKFromRSA(&priv.PublicKey, "kid-1")
	js := newJWKSServer(t, []jwksKey{jwk})
	v, _ := NewJWKSVerifier(JWKSConfig{URL: js.URL(), MissCooldown: time.Millisecond})

	// Token signed by priv2 with a kid that's not in the JWKS.
	tok, _ := SignRS256(priv2, "kid-other", Claims{
		Subject:   "u",
		ExpiresAt: time.Now().Add(time.Hour).Unix(),
	})
	_, err := v.Verify(tok)
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
	if fetches := js.Fetches(); fetches < 1 {
		t.Errorf("expected at least one JWKS fetch on miss, got %d", fetches)
	}
}

func TestJWKS_KeyRotation(t *testing.T) {
	priv1, _ := rsa.GenerateKey(cryptoRand.Reader, 2048)
	priv2, _ := rsa.GenerateKey(cryptoRand.Reader, 2048)

	// Start with kid-1.
	jwk1 := JWKFromRSA(&priv1.PublicKey, "kid-1")
	js := newJWKSServer(t, []jwksKey{jwk1})
	v, _ := NewJWKSVerifier(JWKSConfig{URL: js.URL(), MissCooldown: time.Millisecond})

	// Verify with kid-1 — fetches JWKS once.
	tok1, _ := SignRS256(priv1, "kid-1", Claims{
		Subject:   "u1",
		ExpiresAt: time.Now().Add(time.Hour).Unix(),
	})
	if _, err := v.Verify(tok1); err != nil {
		t.Fatalf("kid-1 verify: %v", err)
	}

	// Rotate: the JWKS now exposes kid-2 only.
	jwk2 := JWKFromRSA(&priv2.PublicKey, "kid-2")
	js.keys = []jwksKey{jwk2}

	tok2, _ := SignRS256(priv2, "kid-2", Claims{
		Subject:   "u2",
		ExpiresAt: time.Now().Add(time.Hour).Unix(),
	})
	c, err := v.Verify(tok2)
	if err != nil {
		t.Fatalf("kid-2 verify after rotation: %v", err)
	}
	if c.Subject != "u2" {
		t.Errorf("subject: %q", c.Subject)
	}
}

func TestJWKS_AlgMustMatchJWKAlg(t *testing.T) {
	priv, _ := rsa.GenerateKey(cryptoRand.Reader, 2048)
	jwk := JWKFromRSA(&priv.PublicKey, "kid-1")
	jwk.Alg = "RS256"
	js := newJWKSServer(t, []jwksKey{jwk})
	v, _ := NewJWKSVerifier(JWKSConfig{URL: js.URL()})

	// Manually craft a token with header alg=RS384 (mismatch with JWK alg).
	tok, _ := signWithCustomAlg(priv, "kid-1", "RS384", Claims{
		Subject:   "u",
		ExpiresAt: time.Now().Add(time.Hour).Unix(),
	})
	_, err := v.Verify(tok)
	if !errors.Is(err, ErrInvalidToken) || !strings.Contains(err.Error(), "does not match") {
		t.Errorf("expected alg-mismatch error, got %v", err)
	}
}

func signWithCustomAlg(priv *rsa.PrivateKey, kid, alg string, claims Claims) (string, error) {
	header := map[string]string{"alg": alg, "typ": "JWT", "kid": kid}
	var hash crypto.Hash
	switch alg {
	case "RS256":
		hash = crypto.SHA256
	case "RS384":
		hash = crypto.SHA384
	case "RS512":
		hash = crypto.SHA512
	default:
		hash = crypto.SHA256
	}
	return signWithRSA(priv, hash, header, claims)
}
