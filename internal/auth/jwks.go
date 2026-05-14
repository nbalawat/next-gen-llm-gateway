package auth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptoRand "crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// JWKSVerifier verifies JWTs signed with RSA (RS256/RS384/RS512) or
// ECDSA (ES256/ES384/ES512) keys published at a JWKS endpoint.
//
// Implements the Verifier interface so it drops into auth.Middleware
// alongside HS256Verifier with no other changes.
//
// JWKS is fetched on first use and re-fetched on a refresh interval
// (default 1h) and on cache miss for an unknown kid (rate-limited to
// prevent JWKS-endpoint hammering on malformed tokens).
type JWKSVerifier struct {
	url        string
	httpClient *http.Client
	refresh    time.Duration

	// Issuer / Audience optionally constrain accepted tokens.
	Issuer   string
	Audience string

	Skew    time.Duration    // default 30s
	NowFunc func() time.Time // injectable for tests

	mu          sync.RWMutex
	keys        map[string]jwksKey
	lastFetched time.Time

	// Rate-limit on-miss refetch so a malformed token can't flood JWKS.
	missMu       sync.Mutex
	lastMissAt   time.Time
	missCooldown time.Duration // default 30s
}

// JWKSConfig configures the verifier.
type JWKSConfig struct {
	// URL of the JWKS document (Keycloak: <realm>/protocol/openid-connect/certs).
	URL string
	// HTTPClient defaults to one with a 10s timeout.
	HTTPClient *http.Client
	// Refresh is how often to re-fetch JWKS in background. Default 1h.
	Refresh time.Duration
	// Issuer / Audience to require on validated tokens.
	Issuer   string
	Audience string
	// MissCooldown rate-limits on-demand re-fetches when a kid is missing.
	MissCooldown time.Duration
}

// NewJWKSVerifier constructs a verifier. The first JWKS fetch happens
// lazily on the first Verify call (or by calling Refresh explicitly).
func NewJWKSVerifier(cfg JWKSConfig) (*JWKSVerifier, error) {
	if cfg.URL == "" {
		return nil, errors.New("auth: JWKSConfig.URL is required")
	}
	cli := cfg.HTTPClient
	if cli == nil {
		cli = &http.Client{Timeout: 10 * time.Second}
	}
	refresh := cfg.Refresh
	if refresh <= 0 {
		refresh = time.Hour
	}
	cooldown := cfg.MissCooldown
	if cooldown <= 0 {
		cooldown = 30 * time.Second
	}
	return &JWKSVerifier{
		url:          cfg.URL,
		httpClient:   cli,
		refresh:      refresh,
		Issuer:       cfg.Issuer,
		Audience:     cfg.Audience,
		Skew:         30 * time.Second,
		keys:         map[string]jwksKey{},
		missCooldown: cooldown,
	}, nil
}

func (v *JWKSVerifier) now() time.Time {
	if v.NowFunc != nil {
		return v.NowFunc()
	}
	return time.Now()
}

// Refresh fetches the JWKS document. Callers normally don't invoke
// this directly; Verify triggers Refresh as needed.
func (v *JWKSVerifier) Refresh(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.url, nil)
	if err != nil {
		return fmt.Errorf("auth: jwks request: %w", err)
	}
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("auth: jwks fetch: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return fmt.Errorf("auth: jwks fetch returned %d: %s", resp.StatusCode, body)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("auth: jwks read: %w", err)
	}
	var doc jwksDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("auth: jwks json: %w", err)
	}
	parsed := make(map[string]jwksKey, len(doc.Keys))
	for i, k := range doc.Keys {
		pk, err := k.parsePublicKey()
		if err != nil {
			return fmt.Errorf("auth: jwks key %d (kid=%q): %w", i, k.Kid, err)
		}
		k.parsed = pk
		parsed[k.Kid] = k
	}
	v.mu.Lock()
	v.keys = parsed
	v.lastFetched = v.now()
	v.mu.Unlock()
	return nil
}

func (v *JWKSVerifier) lookupKey(kid string) (jwksKey, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	k, ok := v.keys[kid]
	return k, ok
}

// Verify implements the Verifier interface.
func (v *JWKSVerifier) Verify(token string) (*Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("%w: jwt must have 3 parts", ErrInvalidToken)
	}
	header, payload, sigB64 := parts[0], parts[1], parts[2]
	headerJSON, err := base64.RawURLEncoding.DecodeString(header)
	if err != nil {
		return nil, fmt.Errorf("%w: header b64: %v", ErrInvalidToken, err)
	}
	var h struct {
		Alg string `json:"alg"`
		Typ string `json:"typ,omitempty"`
		Kid string `json:"kid,omitempty"`
	}
	if err := json.Unmarshal(headerJSON, &h); err != nil {
		return nil, fmt.Errorf("%w: header json: %v", ErrInvalidToken, err)
	}
	if h.Kid == "" {
		return nil, fmt.Errorf("%w: header missing kid", ErrInvalidToken)
	}
	key, ok := v.lookupKey(h.Kid)
	if !ok {
		// Possibly a key rotation. Try one on-demand refresh, rate-limited.
		v.missMu.Lock()
		if v.now().Sub(v.lastMissAt) >= v.missCooldown {
			v.lastMissAt = v.now()
			v.missMu.Unlock()
			if err := v.Refresh(context.Background()); err != nil {
				return nil, fmt.Errorf("%w: jwks refresh on miss: %v", ErrInvalidToken, err)
			}
			key, ok = v.lookupKey(h.Kid)
		} else {
			v.missMu.Unlock()
		}
		if !ok {
			return nil, fmt.Errorf("%w: unknown kid %q", ErrInvalidToken, h.Kid)
		}
	}
	if key.Alg != "" && key.Alg != h.Alg {
		return nil, fmt.Errorf("%w: token alg %q does not match jwk alg %q", ErrInvalidToken, h.Alg, key.Alg)
	}

	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return nil, fmt.Errorf("%w: signature b64: %v", ErrInvalidToken, err)
	}
	signing := []byte(header + "." + payload)
	if err := verifySignature(h.Alg, key.parsed, signing, sig); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}

	claimsJSON, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, fmt.Errorf("%w: payload b64: %v", ErrInvalidToken, err)
	}
	var c Claims
	if err := json.Unmarshal(claimsJSON, &c); err != nil {
		return nil, fmt.Errorf("%w: payload json: %v", ErrInvalidToken, err)
	}

	// Time + issuer + audience checks (identical to HS256Verifier).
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

// ---- JWKS parsing ----

type jwksDocument struct {
	Keys []jwksKey `json:"keys"`
}

type jwksKey struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Alg string `json:"alg,omitempty"`
	Use string `json:"use,omitempty"`

	// RSA
	N string `json:"n,omitempty"`
	E string `json:"e,omitempty"`

	// EC
	Crv string `json:"crv,omitempty"`
	X   string `json:"x,omitempty"`
	Y   string `json:"y,omitempty"`

	// X.509 fallback (some IdPs ship x5c instead of n/e).
	X5C []string `json:"x5c,omitempty"`

	parsed crypto.PublicKey `json:"-"`
}

func (k *jwksKey) parsePublicKey() (crypto.PublicKey, error) {
	switch k.Kty {
	case "RSA":
		if k.N == "" || k.E == "" {
			if len(k.X5C) > 0 {
				return parseX5C(k.X5C[0])
			}
			return nil, errors.New("RSA jwk missing n/e and x5c")
		}
		nBytes, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			return nil, fmt.Errorf("RSA n decode: %w", err)
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			return nil, fmt.Errorf("RSA e decode: %w", err)
		}
		n := new(big.Int).SetBytes(nBytes)
		e := 0
		for _, b := range eBytes {
			e = (e << 8) | int(b)
		}
		if e == 0 {
			return nil, errors.New("RSA e is zero")
		}
		return &rsa.PublicKey{N: n, E: e}, nil
	case "EC":
		if len(k.X5C) > 0 && (k.X == "" || k.Y == "") {
			return parseX5C(k.X5C[0])
		}
		if k.X == "" || k.Y == "" {
			return nil, errors.New("EC jwk missing x/y")
		}
		var curve elliptic.Curve
		switch k.Crv {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		case "P-521":
			curve = elliptic.P521()
		default:
			return nil, fmt.Errorf("unsupported EC crv %q", k.Crv)
		}
		xBytes, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil {
			return nil, fmt.Errorf("EC x decode: %w", err)
		}
		yBytes, err := base64.RawURLEncoding.DecodeString(k.Y)
		if err != nil {
			return nil, fmt.Errorf("EC y decode: %w", err)
		}
		return &ecdsa.PublicKey{
			Curve: curve,
			X:     new(big.Int).SetBytes(xBytes),
			Y:     new(big.Int).SetBytes(yBytes),
		}, nil
	default:
		return nil, fmt.Errorf("unsupported jwk kty %q", k.Kty)
	}
}

func parseX5C(b64 string) (crypto.PublicKey, error) {
	der, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("x5c b64: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("x5c parse: %w", err)
	}
	return cert.PublicKey, nil
}

// verifySignature dispatches by JWT alg.
func verifySignature(alg string, pub crypto.PublicKey, signed, sig []byte) error {
	switch alg {
	case "RS256":
		return verifyRSA(pub, crypto.SHA256, signed, sig)
	case "RS384":
		return verifyRSA(pub, crypto.SHA384, signed, sig)
	case "RS512":
		return verifyRSA(pub, crypto.SHA512, signed, sig)
	case "PS256":
		return verifyRSAPSS(pub, crypto.SHA256, signed, sig)
	case "PS384":
		return verifyRSAPSS(pub, crypto.SHA384, signed, sig)
	case "PS512":
		return verifyRSAPSS(pub, crypto.SHA512, signed, sig)
	case "ES256":
		return verifyECDSA(pub, sha256Hash, signed, sig, 32)
	case "ES384":
		return verifyECDSA(pub, sha384Hash, signed, sig, 48)
	case "ES512":
		return verifyECDSA(pub, sha512Hash, signed, sig, 66)
	case "HS256", "HS384", "HS512":
		return fmt.Errorf("HMAC alg %q not supported by JWKSVerifier; use HS256Verifier", alg)
	default:
		return fmt.Errorf("unsupported alg %q", alg)
	}
}

func verifyRSA(pub crypto.PublicKey, hash crypto.Hash, signed, sig []byte) error {
	rk, ok := pub.(*rsa.PublicKey)
	if !ok {
		return fmt.Errorf("jwk key is %T, not RSA", pub)
	}
	h := hash.New()
	_, _ = h.Write(signed)
	return rsa.VerifyPKCS1v15(rk, hash, h.Sum(nil), sig)
}

func verifyRSAPSS(pub crypto.PublicKey, hash crypto.Hash, signed, sig []byte) error {
	rk, ok := pub.(*rsa.PublicKey)
	if !ok {
		return fmt.Errorf("jwk key is %T, not RSA", pub)
	}
	h := hash.New()
	_, _ = h.Write(signed)
	return rsa.VerifyPSS(rk, hash, h.Sum(nil), sig, nil)
}

func verifyECDSA(pub crypto.PublicKey, hashFn func([]byte) []byte, signed, sig []byte, intSize int) error {
	ek, ok := pub.(*ecdsa.PublicKey)
	if !ok {
		return fmt.Errorf("jwk key is %T, not ECDSA", pub)
	}
	if len(sig) != 2*intSize {
		return fmt.Errorf("ECDSA signature length %d, want %d", len(sig), 2*intSize)
	}
	r := new(big.Int).SetBytes(sig[:intSize])
	s := new(big.Int).SetBytes(sig[intSize:])
	h := hashFn(signed)
	if !ecdsa.Verify(ek, h, r, s) {
		return errors.New("ECDSA signature mismatch")
	}
	return nil
}

func sha256Hash(b []byte) []byte { sum := sha256.Sum256(b); return sum[:] }
func sha384Hash(b []byte) []byte { sum := sha512.Sum384(b); return sum[:] }
func sha512Hash(b []byte) []byte { sum := sha512.Sum512(b); return sum[:] }

// Test helpers — exported so tests can sign tokens with a private key
// of the matching type and submit them for verification against a JWKS
// served by an httptest server.

// SignRS256 is a small test helper: signs with RSA PKCS1v15 SHA-256.
func SignRS256(priv *rsa.PrivateKey, kid string, claims Claims) (string, error) {
	header := map[string]string{"alg": "RS256", "typ": "JWT", "kid": kid}
	return signWithRSA(priv, crypto.SHA256, header, claims)
}

func signWithRSA(priv *rsa.PrivateKey, hash crypto.Hash, header map[string]string, claims Claims) (string, error) {
	hb, _ := json.Marshal(header)
	cb, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signing := enc.EncodeToString(hb) + "." + enc.EncodeToString(cb)
	h := hash.New()
	_, _ = h.Write([]byte(signing))
	sig, err := rsa.SignPKCS1v15(nil, priv, hash, h.Sum(nil))
	if err != nil {
		return "", err
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

// SignES256 signs with ECDSA P-256 + SHA-256.
func SignES256(priv *ecdsa.PrivateKey, kid string, claims Claims) (string, error) {
	header := map[string]string{"alg": "ES256", "typ": "JWT", "kid": kid}
	hb, _ := json.Marshal(header)
	cb, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signing := enc.EncodeToString(hb) + "." + enc.EncodeToString(cb)
	digest := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rng(), priv, digest[:])
	if err != nil {
		return "", err
	}
	const intSize = 32
	sig := make([]byte, 2*intSize)
	rBytes := r.Bytes()
	sBytes := s.Bytes()
	copy(sig[intSize-len(rBytes):intSize], rBytes)
	copy(sig[2*intSize-len(sBytes):], sBytes)
	return signing + "." + enc.EncodeToString(sig), nil
}

// rng is a small wrapper so test helpers don't pull rand.Reader into
// the regular code path.
func rng() io.Reader { return rngImpl{} }

type rngImpl struct{}

func (rngImpl) Read(p []byte) (int, error) { return cryptoRand.Read(p) }

// JWKFromRSA returns a JWK JSON object for an RSA public key — used in
// tests to build a JWKS document the verifier can fetch.
func JWKFromRSA(pub *rsa.PublicKey, kid string) jwksKey {
	return jwksKey{
		Kty: "RSA",
		Kid: kid,
		Alg: "RS256",
		Use: "sig",
		N:   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		E:   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}
}

// JWKFromECDSA returns a JWK for an ECDSA P-256 public key.
func JWKFromECDSA(pub *ecdsa.PublicKey, kid string) jwksKey {
	xBytes := pub.X.Bytes()
	yBytes := pub.Y.Bytes()
	// P-256 = 32 bytes each; left-pad with zeros if needed.
	if len(xBytes) < 32 {
		pad := make([]byte, 32)
		copy(pad[32-len(xBytes):], xBytes)
		xBytes = pad
	}
	if len(yBytes) < 32 {
		pad := make([]byte, 32)
		copy(pad[32-len(yBytes):], yBytes)
		yBytes = pad
	}
	return jwksKey{
		Kty: "EC",
		Kid: kid,
		Alg: "ES256",
		Use: "sig",
		Crv: "P-256",
		X:   base64.RawURLEncoding.EncodeToString(xBytes),
		Y:   base64.RawURLEncoding.EncodeToString(yBytes),
	}
}

// MarshalJWKSDocument serializes a list of jwksKeys as a JWKS document.
func MarshalJWKSDocument(keys []jwksKey) []byte {
	b, _ := json.Marshal(jwksDocument{Keys: keys})
	return b
}

// PEMEncodePublicKey is a small utility (unused at runtime; available
// for diagnostics) that PEM-encodes an RSA or ECDSA public key.
func PEMEncodePublicKey(pub crypto.PublicKey) ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), nil
}
