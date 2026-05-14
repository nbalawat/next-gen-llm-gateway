# FedRAMP Moderate — control mapping

FedRAMP Moderate consumes ~325 controls from NIST SP 800-53 Rev. 5. This document maps the gateway-side implementations to the controls the gateway itself can satisfy; surrounding controls (vulnerability management, incident response procedures, ATO documentation) live with the agency/CSP.

This document presupposes the gateway is built with `-tags=fips`, configured with `compliance.USOnly()`, and deployed in a FedRAMP-authorized environment.

## Access Control (AC)

| Control | Implementation in this repo |
|---|---|
| AC-2 — Account management | Identity via OIDC JWT; agent identities issued via RFC 8693 token exchange; audit records every actor change | `internal/auth/{jwt,jwks,middleware}.go` |
| AC-3 — Access enforcement | OPA Decision API at every authorization boundary | `internal/policy/opa.go` |
| AC-4 — Information flow enforcement | Strict capability negotiation refuses mismatched provider dispatch | `internal/llm/middleware/capability/capability.go` |
| AC-5 — Separation of duties | Sensitive-tool approval requires a distinct approver from the agent submitting | `internal/mcp/approval/approval.go` |
| AC-6 — Least privilege | OPA policies grant only required tools/models per actor; capability set on the request bounds what the model may do | `internal/policy/opa.go`, `internal/llm/middleware/capability/` |
| AC-12 — Session termination | MCP session TTL; JWT expiration enforced by verifier | `internal/mcp/server/session.go`, `internal/auth/jwt.go` |

## Audit and Accountability (AU)

| Control | Implementation |
|---|---|
| AU-2 — Audit events | Every LLM admit, MCP dispatch, approval decision, capability refusal, quota refusal recorded | `internal/audit/audit.go` |
| AU-3 — Content of audit records | Three-tuple actor, route, model, capabilities, redactions, token counts, cost, latency, outcome | `internal/audit/audit.go` `Event` struct |
| AU-4 — Audit storage capacity | Postgres-backed audit with retention policy; NDJSON cold-store export | `internal/audit/postgres.go`, `/v1/audit` |
| AU-5 — Response to audit failures | Audit write failures logged via `slog.Warn`; production wires this into alerting | `cmd/llm-gateway/main.go` |
| AU-6 — Audit review | Hash chain `Verify()` returns first chain-break error; supports daily integrity sweeps | `internal/audit/audit.go` |
| AU-9 — Protection of audit information | Hash chain detects post-hoc tampering; Postgres role-based access control | `internal/audit/postgres.go` |
| AU-10 — Non-repudiation | Three-tuple actor + hash-chained log proves the attribution and the order of events | `internal/audit/audit.go`, `internal/tenant/context.go` |
| AU-11 — Audit record retention | Operator-configurable retention; cold export to object storage for long-term hold | — |
| AU-12 — Audit generation | Every middleware emits an audit row at terminal points | `cmd/llm-gateway/main.go` `auditWrap` |

## Configuration Management (CM)

| Control | Implementation |
|---|---|
| CM-2 — Baseline configuration | Git-backed registry config (planned via `internal/registry.LoadYAMLFile`) + docker-compose + Helm chart constitute the baseline | `internal/registry/yaml.go`, `deploy/` |
| CM-3 — Configuration change control | Every registry alias change is a Git commit; the control plane distributes config bundles via OCI registry | `docs/PLAN.md` |
| CM-7 — Least functionality | Capability matrix declares which models offer which features; non-declared features cannot be invoked | `internal/llm/middleware/capability/` |

## Identification and Authentication (IA)

| Control | Implementation |
|---|---|
| IA-2 — Identification and authentication (organizational users) | OIDC RS256/ES256 via JWKSVerifier; FIPS-validated TLS via `-tags=fips` | `internal/auth/jwks.go`, `internal/compliance/fips_enabled.go` |
| IA-3 — Device identification (mTLS) | XFCC parsing + direct `r.TLS.PeerCertificates` extraction; SPIFFE URI support | `internal/auth/mtls.go` |
| IA-5 — Authenticator management | JWT verification with issuer/audience constraints + expiration; rotation supported via JWKS refresh | `internal/auth/jwks.go` |
| IA-7 — Cryptographic module authentication | When built with `-tags=fips`, crypto/tls is linked against a FIPS 140-2/3 validated module | `internal/compliance/fips_enabled.go` |
| IA-8 — Identification and authentication (non-organizational users) | RFC 8693 token exchange flattens agent-on-behalf-of-user actor for non-organizational user accountability | `internal/auth/jwt.go`, `internal/auth/middleware.go` (`act` claim handling) |

## System and Communications Protection (SC)

| Control | Implementation |
|---|---|
| SC-7 — Boundary protection | Gateway is the single egress to external LLM providers; mTLS on ingress; TLS on egress | `cmd/llm-gateway/main.go`, `internal/auth/mtls.go` |
| SC-8 — Transmission integrity | TLS everywhere; HTTP/2 hop-by-hop integrity (TLS guarantees) | `net/http` defaults |
| SC-12 — Cryptographic key establishment | Per-tenant API keys in Vault; KMS-managed envelope encryption for Vault | Helm `secretKeyRef`, Vault config |
| SC-13 — Cryptographic protection | FIPS-validated crypto via `-tags=fips` | `internal/compliance/fips.go` |
| SC-17 — PKI certificates | mTLS via XFCC or `r.TLS.PeerCertificates` populates workload identity | `internal/auth/mtls.go` |
| SC-28 — Protection of information at rest | Postgres at-rest encryption + KMS-managed keys; provider keys in Vault | — |

## System and Information Integrity (SI)

| Control | Implementation |
|---|---|
| SI-3 — Malicious code protection | Distroless image with no shell or package manager; Trivy scan on every build | `.goreleaser.yaml`, `deploy/compose/Dockerfile.gateway` |
| SI-7 — Software integrity | Reproducible builds via goreleaser; cosign-signed binaries and images; SBOM via syft | `.goreleaser.yaml` |
| SI-10 — Information input validation | Wire-format parsers with capability inference; reject malformed input with HTTP 400 | `internal/llm/ingress/`, `internal/mcp/server/http.go` |
| SI-12 — Information output filtering | PII filter chain redacts findings before egress to providers | `internal/safety/pii/pii.go` |

## Data Residency (US-only mode)

Built into the gateway via `internal/compliance.USOnly(registry)`. When enabled:

- Registry resolutions tagged with non-US regions are filtered out.
- Resolutions without a `Region` tag are rejected by default (operator must be explicit).
- Audit log entries include the resolved region for provenance.

## FIPS-mode operational notes

The `-tags=fips` build does not, by itself, produce a FIPS-validated binary. It activates the path the binary will follow when linked against a FIPS-validated TLS module. Options:

1. **Microsoft Go fips**: Replace the upstream Go toolchain with [microsoft/go](https://github.com/microsoft/go) and set `GOFIPS=1 GOEXPERIMENT=systemcrypto`.
2. **Red Hat Go (RHEL/UBI image)**: Use the `golang` package from RHEL 9 in the builder stage of `deploy/compose/Dockerfile.gateway`.
3. **BoringCrypto Go**: Build from `go.googlesource.com/go` with the `boringcrypto` branch.

After the build, validate FIPS mode at runtime by checking the startup banner emitted by `compliance.Banner()` — it includes the line `FIPS: enabled` only if the binary was compiled with `-tags=fips`. **The banner declares the build's intent; actual FIPS validation is the operator's responsibility to verify against the linked module's certificate.**

## Operator checklist for FedRAMP-ready deployment

1. Build with `-tags=fips` against a FIPS-validated Go toolchain.
2. Configure `compliance.USOnly(registry)` to constrain data residency.
3. Pin the deploy region in the Helm chart to a FedRAMP-authorized cloud region.
4. Use FedRAMP-authorized provider tiers (Azure OpenAI in a FedRAMP boundary; Anthropic via partner authorization).
5. Submit the gateway-side control mapping (this document) plus the provider's SaaS authorization (Anthropic/OpenAI/etc.) as part of the SSP.
6. Annual penetration test scope must include the gateway boundary.

This control mapping is a starting point. The full FedRAMP authorization process is multi-month, multi-party, and outside the scope of the gateway codebase itself.
