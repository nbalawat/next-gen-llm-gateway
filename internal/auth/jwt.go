// Package auth implements JWT verification, mTLS client-cert parsing,
// and the HTTP middleware that builds the three-tuple actor context
// for downstream handlers.
//
// The Verifier interface decouples the signature algorithm from the
// middleware. The HS256 verifier shipped here is a real, self-contained
// implementation suitable for service-to-service authentication with a
// shared symmetric secret. For OIDC RS256/ES256 with JWKS (Keycloak,
// Okta, Entra), a JWKSVerifier implementation can be plugged in via
// the same Verifier interface; the only external dependency it adds is
// JWKS fetching, which is straightforward HTTP.
package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Claims is the subset of standard JWT claims plus gateway-specific
// fields the middleware uses to build an Actor.
type Claims struct {
	Issuer    string   `json:"iss,omitempty"`
	Subject   string   `json:"sub,omitempty"`
	Audience  Audience `json:"aud,omitempty"`
	ExpiresAt int64    `json:"exp,omitempty"`
	IssuedAt  int64    `json:"iat,omitempty"`
	NotBefore int64    `json:"nbf,omitempty"`
	JTI       string   `json:"jti,omitempty"`

	// Gateway-specific:
	Tenant   string `json:"tenant,omitempty"`
	Email    string `json:"email,omitempty"`
	AgentID  string `json:"agent_id,omitempty"`
	AgentName string `json:"agent_name,omitempty"`
	// ActAs is RFC 8693 token exchange "act" claim; when present, this
	// token represents an agent acting on behalf of a user (sub).
	ActAs *ActorClaim `json:"act,omitempty"`
}

// ActorClaim is the structure of the "act" claim per RFC 8693.
type ActorClaim struct {
	Subject string `json:"sub"`
	Email   string `json:"email,omitempty"`
}

// Audience accepts either a single string or an array of strings per
// the JWT RFC.
type Audience []string

func (a *Audience) UnmarshalJSON(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*a = Audience{s}
		return nil
	}
	var list []string
	if err := json.Unmarshal(b, &list); err != nil {
		return err
	}
	*a = list
	return nil
}

func (a Audience) MarshalJSON() ([]byte, error) {
	switch len(a) {
	case 0:
		return []byte(`null`), nil
	case 1:
		return json.Marshal(a[0])
	default:
		return json.Marshal([]string(a))
	}
}

// Verifier validates a token string and returns its Claims.
type Verifier interface {
	Verify(token string) (*Claims, error)
}

// HS256Verifier is a real HMAC-SHA256 verifier suitable for s2s auth
// with a shared secret. Token format is standard JWT: <header>.<payload>.<signature>.
type HS256Verifier struct {
	Secret []byte
	// Issuer, Audience optionally constrain accepted tokens.
	Issuer    string
	Audience  string
	Skew      time.Duration // clock skew allowance, defaults to 30s
	NowFunc   func() time.Time // injectable for tests
}

func (v *HS256Verifier) now() time.Time {
	if v.NowFunc != nil {
		return v.NowFunc()
	}
	return time.Now()
}

// ErrInvalidToken wraps token-validation failures.
var ErrInvalidToken = errors.New("auth: invalid token")

func (v *HS256Verifier) Verify(token string) (*Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("%w: jwt must have 3 dot-separated parts", ErrInvalidToken)
	}
	headerJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("%w: header b64: %v", ErrInvalidToken, err)
	}
	var header struct {
		Alg string `json:"alg"`
		Typ string `json:"typ,omitempty"`
		Kid string `json:"kid,omitempty"`
	}
	if err := json.Unmarshal(headerJSON, &header); err != nil {
		return nil, fmt.Errorf("%w: header json: %v", ErrInvalidToken, err)
	}
	if header.Alg != "HS256" {
		return nil, fmt.Errorf("%w: alg=%q (want HS256)", ErrInvalidToken, header.Alg)
	}

	// Verify signature.
	signed := parts[0] + "." + parts[1]
	mac := hmac.New(sha256.New, v.Secret)
	_, _ = mac.Write([]byte(signed))
	expected := mac.Sum(nil)
	gotSig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, fmt.Errorf("%w: signature b64: %v", ErrInvalidToken, err)
	}
	if subtle.ConstantTimeCompare(expected, gotSig) != 1 {
		return nil, fmt.Errorf("%w: signature mismatch", ErrInvalidToken)
	}

	// Decode claims.
	claimsJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("%w: payload b64: %v", ErrInvalidToken, err)
	}
	var c Claims
	if err := json.Unmarshal(claimsJSON, &c); err != nil {
		return nil, fmt.Errorf("%w: payload json: %v", ErrInvalidToken, err)
	}

	// Time-based checks.
	skew := v.Skew
	if skew == 0 {
		skew = 30 * time.Second
	}
	now := v.now()
	if c.ExpiresAt > 0 && now.After(time.Unix(c.ExpiresAt, 0).Add(skew)) {
		return nil, fmt.Errorf("%w: expired", ErrInvalidToken)
	}
	if c.NotBefore > 0 && now.Add(skew).Before(time.Unix(c.NotBefore, 0)) {
		return nil, fmt.Errorf("%w: not yet valid", ErrInvalidToken)
	}

	// Issuer/audience constraints.
	if v.Issuer != "" && c.Issuer != v.Issuer {
		return nil, fmt.Errorf("%w: issuer %q != %q", ErrInvalidToken, c.Issuer, v.Issuer)
	}
	if v.Audience != "" {
		found := false
		for _, a := range c.Audience {
			if a == v.Audience {
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("%w: audience %v does not include %q", ErrInvalidToken, []string(c.Audience), v.Audience)
		}
	}
	return &c, nil
}

// SignHS256 produces a token for testing. (Not used in the data plane;
// the gateway only verifies tokens minted by Keycloak.)
func SignHS256(secret []byte, claims Claims) (string, error) {
	header := map[string]string{"alg": "HS256", "typ": "JWT"}
	hb, _ := json.Marshal(header)
	cb, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signing := enc.EncodeToString(hb) + "." + enc.EncodeToString(cb)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(signing))
	return signing + "." + enc.EncodeToString(mac.Sum(nil)), nil
}
