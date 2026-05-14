# SOC 2 Type II — control mapping

This document maps the gateway's implemented controls to the [SOC 2 Trust Services Criteria](https://www.aicpa-cima.com/topic/audit-assurance/audit-and-assurance-greater-than-soc-2) (Security, Availability, Confidentiality, Processing Integrity, Privacy). It is the artifact a SOC 2 auditor uses when sampling evidence from the gateway.

The gateway is one component of a wider control environment; the table below covers the controls the gateway *itself* implements. Surrounding controls (HR vetting, change management, vulnerability scanning at the org level) are the auditee's responsibility.

## Common Criteria (CC) — Security

| Control | Implementation in this repo | Evidence |
|---|---|---|
| CC1.1 — Integrity & ethical values | N/A (organizational) | — |
| CC2.1 — Information system criteria | Decision ledger in `docs/PLAN.md` | `docs/PLAN.md` |
| CC3.1 — Risk identification | Scope risks documented in `docs/PLAN.md` § 5 | `docs/PLAN.md#5-scope-risks-flagged-for-owner-review` |
| CC5.1 — Logical access controls (authentication) | OIDC JWT (HS256 and RS256/ES256 via JWKS) + mTLS XFCC + RFC 8693 token exchange | `internal/auth/{jwt,jwks,mtls,middleware}.go` |
| CC5.2 — Logical access controls (authorization) | OPA Decision API at every authorization boundary (LLM admit, MCP dispatch, sensitive-tool approval) | `internal/policy/opa.go` |
| CC5.3 — Identity attribution | Three-tuple actor (workload + user + agent) propagated on `context.Context` | `internal/tenant/context.go`, `internal/auth/middleware.go` |
| CC6.1 — Logical access — credentials | Provider keys per-tenant via Vault; never written to disk by gateway; BYOK supported | `cmd/llm-gateway/main.go` (env), Helm `secretKeyRef` in `deploy/helm/` |
| CC6.6 — Logical access — encryption in transit | TLS for all upstream provider calls; mTLS supported on ingress via XFCC and Go's `r.TLS.PeerCertificates` | `internal/auth/mtls.go` |
| CC6.7 — Logical access — encryption at rest | Audit log and approval store in Postgres with at-rest encryption (DB-side); no plaintext credentials at rest | `internal/audit/postgres.go`, `internal/mcp/approval/postgres.go` |
| CC6.8 — Logical access — unauthorized access detection | Hash-chained audit log; `Verify()` returns first chain-break error pointing at the seq | `internal/audit/audit.go` (`Verify()`), `internal/audit/postgres.go` |
| CC7.1 — System operations — monitoring | OpenTelemetry traces/metrics/logs throughout; GenAI semantic conventions | `internal/observability/` (planned), `cmd/llm-gateway/main.go` |
| CC7.2 — System operations — incident response | Approval workflow pauses sensitive actions; Wait()+Decide() with structured Reason and DecisionBy fields | `internal/mcp/approval/` |
| CC7.3 — System operations — security event response | Audit log identifies actor + decision + outcome per event; NDJSON export for SIEM ingest | `/v1/audit` NDJSON endpoint |
| CC8.1 — Change management — software changes | Reproducible builds (goreleaser); cosign-signed images; SBOM via syft; Trivy scan on every build | `.goreleaser.yaml` |
| CC9.1 — Risk mitigation — backup | Postgres backup is the operator's responsibility; audit chain semantically robust to backup-restore | — |
| CC9.2 — Vendor management | Provider list documented in `docs/PLAN.md`; vendor SOC reports collected separately | — |

## Availability (A) — recommended additional criteria

| Control | Implementation |
|---|---|
| A1.1 — Capacity management | Per-tenant token-bucket quotas with reservation/settlement | `internal/llm/middleware/quota/` |
| A1.2 — System availability | Horizontally scaled stateless gateway; sessions in Redis; approvals in Postgres | `deploy/helm/` |
| A1.3 — Backup and recovery | Postgres point-in-time recovery (operator responsibility); audit chain is append-only | — |

## Confidentiality (C)

| Control | Implementation |
|---|---|
| C1.1 — Confidential data identification | PII filter chain categorizes data: emails, SSNs, credit cards (Luhn-verified), phones, IPs, JWTs, private keys, AWS keys | `internal/safety/pii/pii.go` |
| C1.2 — Confidential data disposal | Audit log stores only redacted IR digest by default; raw bodies excluded unless tenant opts in via legal-hold tier | `internal/audit/audit.go` (`BodyDigest`) |

## Processing Integrity (PI)

| Control | Implementation |
|---|---|
| PI1.1 — System processing integrity | Strict capability negotiation refuses mismatch; no silent downgrade | `internal/llm/middleware/capability/capability.go` |
| PI1.2 — Data quality | IR content-block model preserves provider-native fields end-to-end; tested via adapter contract tests | `internal/llm/adapters/*/`, `internal/llm/router/router_test.go` |

## Privacy (P)

| Control | Implementation |
|---|---|
| P1.1 — Privacy notice | Per-tenant PII policy declares `redact | block | allow` per category | `internal/safety/pii/pii.go` |
| P3.1 — Choice and consent | Tenants opt in to provider list; BYOK supported so customer data never crosses to a key the gateway-operator controls | `cmd/llm-gateway/main.go` |
| P4.1 — Collection limitation | Audit log records categorized counts of PII findings, not raw values | `internal/audit/audit.go` (`Redactions` field) |

## Auditor sampling guidance

When sampling evidence:

1. **Hash chain integrity** — `curl /v1/audit | head -100` then `audit verify` (or query Postgres directly). The chain must verify across every retained row.
2. **Identity attribution** — Pick any audit row and confirm `actor_workload`, `actor_user`, `actor_agent` are populated for non-anonymous calls. Match to Keycloak's user database.
3. **PII redaction** — Submit a request with a synthetic SSN to a test tenant. Verify the audit row shows `redactions: [ssn=1]` and the upstream provider never received the raw value (inspect provider's request log).
4. **Sensitive-tool approval** — Submit a write tool call. Verify the gateway suspends; verify the upstream is not called; record the approval decision; verify the upstream is called only after.
5. **Failover behavior** — Take down the primary provider for a model alias. Verify subsequent calls succeed against the secondary, recorded in `audit_log.resolved_provider`.
