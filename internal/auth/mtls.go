package auth

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/url"
	"strings"
)

// ClientCertInfo carries the parsed identity from a client certificate.
type ClientCertInfo struct {
	Subject string
	// SPIFFEID is the URI-SAN that begins with spiffe://, if any.
	SPIFFEID string
}

// ParseForwardedClientCert decodes the Envoy / Istio header
// `X-Forwarded-Client-Cert` (XFCC) into a ClientCertInfo. The XFCC
// format is comma-separated certs; each cert is a list of key=value
// pairs (URI=, SAN=, By=, Hash=, Cert=). We pull the first cert's
// SPIFFE-style URI when present.
func ParseForwardedClientCert(header string) (ClientCertInfo, error) {
	if header == "" {
		return ClientCertInfo{}, fmt.Errorf("auth: empty XFCC header")
	}
	// Use only the first cert in a chain.
	first := header
	if i := strings.Index(header, ","); i > 0 {
		first = header[:i]
	}
	out := ClientCertInfo{}
	for _, kv := range strings.Split(first, ";") {
		kv = strings.TrimSpace(kv)
		if kv == "" {
			continue
		}
		eq := strings.Index(kv, "=")
		if eq <= 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(kv[:eq]))
		value := strings.Trim(strings.TrimSpace(kv[eq+1:]), `"`)
		switch key {
		case "subject":
			out.Subject = value
		case "uri":
			if strings.HasPrefix(value, "spiffe://") {
				out.SPIFFEID = value
			}
		}
	}
	if out.SPIFFEID == "" && out.Subject == "" {
		return ClientCertInfo{}, fmt.Errorf("auth: XFCC had no Subject or URI=spiffe://")
	}
	return out, nil
}

// ParseClientCertPEM extracts identity from a PEM-encoded client cert
// (used when the upstream LB forwards the full cert rather than XFCC).
func ParseClientCertPEM(certPEM string) (ClientCertInfo, error) {
	block, _ := pem.Decode([]byte(certPEM))
	if block == nil {
		return ClientCertInfo{}, fmt.Errorf("auth: no PEM block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return ClientCertInfo{}, fmt.Errorf("auth: parse cert: %w", err)
	}
	out := ClientCertInfo{
		Subject: cert.Subject.String(),
	}
	for _, u := range cert.URIs {
		if u.Scheme == "spiffe" {
			out.SPIFFEID = u.String()
			break
		}
	}
	return out, nil
}

// parseSpiffe is a small helper that pulls the trust domain + workload
// path from a SPIFFE id.
func parseSpiffe(spiffeID string) (trustDomain string, workload string, err error) {
	u, err := url.Parse(spiffeID)
	if err != nil {
		return "", "", err
	}
	if u.Scheme != "spiffe" {
		return "", "", fmt.Errorf("not a spiffe id: %q", spiffeID)
	}
	return u.Host, strings.TrimPrefix(u.Path, "/"), nil
}
