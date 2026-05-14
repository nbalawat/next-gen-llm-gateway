# HIPAA — control mapping

The gateway is a Business Associate of a Covered Entity when deployed in a healthcare environment handling Protected Health Information (PHI). This document maps the gateway's implemented controls to the relevant 45 CFR § 164 standards.

## Privacy Rule (45 CFR § 164.500 et seq.)

| Standard | Implementation in this repo | Evidence |
|---|---|---|
| § 164.502(b) — Minimum necessary | PII filter chain redacts categories at the tenant's policy. Healthcare tenants set `medical_record_number`, `patient_name`, `dob` to `block` so PHI cannot leave the gateway perimeter unredacted | `internal/safety/pii/pii.go` |
| § 164.506(c) — Disclosure for treatment, payment, operations | Logged via audit-log `actor_user` + `purpose` (operator passes via OPA decision input) | `internal/policy/opa.go` |
| § 164.508 — Authorization for non-treatment uses | OPA policies condition on the obligation `require_authorization` flag and the gateway records the authorization context in audit | `internal/audit/audit.go` |
| § 164.524 — Patient access | Out of scope for the gateway (patient access is a Covered Entity workflow); audit log supports retrieval by patient id when configured | — |
| § 164.528 — Accounting of disclosures | Hash-chained audit log provides cryptographically-verified disclosure history queryable by patient id | `internal/audit/audit.go` `Verify()` |

## Security Rule (45 CFR § 164.302 et seq.)

### Administrative safeguards

| Standard | Implementation |
|---|---|
| § 164.308(a)(1) — Security management process | Risk analysis in `docs/PLAN.md` § 5; periodic review via decision-ledger update protocol | `docs/PLAN.md` |
| § 164.308(a)(3) — Workforce security | Out of scope for the gateway (covered by IdP / IAM) | — |
| § 164.308(a)(4) — Information access management | Three-tuple actor + OPA decisions per access | `internal/auth/`, `internal/policy/` |
| § 164.308(a)(5) — Security awareness | Operational guidance in `docs/SCENARIOS.md` § 5 (regulated healthcare triage) | — |
| § 164.308(a)(6) — Security incident procedures | Approval workflow's `DecisionExpired` + audit log + alert hooks form the incident pipeline | `internal/mcp/approval/`, `/v1/approvals` API |
| § 164.308(a)(7) — Contingency plan | Stateless data plane; durable state in Postgres + Redis with backup/recovery as operator concern | — |
| § 164.308(a)(8) — Evaluation | Hash-chain verification + decision-log replay enable periodic self-audit | `internal/audit/audit.go` `Verify()` |
| § 164.308(b) — Business Associate Contracts | Out of scope; legal artifact | — |

### Physical safeguards

| Standard | Implementation |
|---|---|
| § 164.310 — Physical access | Operator-managed (data center, cloud region pinning) | `internal/compliance/region.go` (US-only pin) |

### Technical safeguards

| Standard | Implementation in this repo |
|---|---|
| § 164.312(a)(1) — Access control — Unique user identification | JWT `sub` claim is the unique user id; mTLS subject is the unique workload id | `internal/auth/jwt.go`, `internal/auth/mtls.go` |
| § 164.312(a)(2)(i) — Automatic logoff | MCP session expiration via TTL; JWT expiration enforced by verifier | `internal/auth/jwt.go` (`ExpiresAt` check) |
| § 164.312(a)(2)(iii) — Encryption and decryption (in transit) | TLS for upstream provider calls; mTLS supported on ingress | `internal/llm/adapters/`, `internal/auth/mtls.go` |
| § 164.312(a)(2)(iv) — Encryption and decryption (at rest) | Postgres at-rest encryption (DB-side); per-tenant provider keys in Vault | — |
| § 164.312(b) — Audit controls | Hash-chained append-only audit log; SHA-256 integrity check; tamper detection via `Verify()` | `internal/audit/audit.go`, `internal/audit/postgres.go` |
| § 164.312(c)(1) — Integrity | Hash chain detects modification of any past row | `internal/audit/audit_test.go` (`TestMemorySink_VerifyDetectsTampering`) |
| § 164.312(d) — Person or entity authentication | OIDC JWT with optional RFC 8693 token exchange for on-behalf-of attribution | `internal/auth/middleware.go` |
| § 164.312(e)(1) — Transmission security | TLS everywhere; FIPS-validated module available via `-tags=fips` build | `internal/compliance/fips_enabled.go` |

## Breach Notification Rule (45 CFR § 164.400 et seq.)

| Element | Implementation |
|---|---|
| Breach detection | Audit log `Verify()` detects tampering; PII filter detects unexpected disclosures via category counts | `internal/audit/audit.go`, `internal/safety/pii/` |
| Breach assessment | NDJSON export from `/v1/audit` enables forensic review by tenant id, actor, time window | `/v1/audit` endpoint |
| Notification timeline | Operator responsibility; gateway provides the data, not the workflow | — |

## Operator checklist for HIPAA-ready deployment

Before treating the gateway as HIPAA-ready in production, an operator must:

1. **Execute a Business Associate Agreement** with each enabled LLM provider (Anthropic, OpenAI, Google all offer BAAs on their enterprise tiers).
2. **Pin region** via `internal/compliance.USOnly(registry)` so PHI does not cross to non-US data centers.
3. **Configure PII policy** with `block` action on PHI categories.
4. **Enable Postgres at-rest encryption** for both the audit log database and the approval store database.
5. **Rotate Vault unseal keys** per BCP/DR plan.
6. **Set up SIEM ingestion** of `/v1/audit` NDJSON export.
7. **Apply** `docs/compliance/SOC2.md` checklist for shared controls.

A HIPAA risk analysis (45 CFR § 164.308(a)(1)(ii)(A)) for the gateway component must be completed and refreshed annually; the auditor's threat model should be appended to `docs/compliance/RISK_ANALYSIS.md` (created when the deployment is established).
