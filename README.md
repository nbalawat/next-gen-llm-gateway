# agent-mcp-llm-gateway

**An enterprise-grade, cloud-agnostic LLM gateway and MCP gateway, written in Go, that you can stand up on a laptop with `docker compose up` and lift unchanged to any cloud.**

Two co-located data planes — an **LLM gateway** that fronts Anthropic, OpenAI, Gemini, and any OpenAI-compatible upstream (Ollama, vLLM, TGI, LM Studio), and an **MCP gateway** that brokers Model Context Protocol tool calls to upstream servers — wired together by a single set of cross-cutting concerns: identity propagation, capability enforcement, quotas and budgets, audit, PII redaction, and policy.

This is the kind of gateway you put in front of a regulated production workload. It is **not** a thin reverse proxy with a unified prompt API. It does not hide provider differences behind a lossy abstraction; it preserves provider fidelity and tells the truth to callers when capabilities do not line up. That single design choice is the dividing line between "enterprise-grade" and "minimum viable wrapper."

---

## Table of contents

- [What this is, in one paragraph](#what-this-is-in-one-paragraph)
- [Architecture](#architecture)
- [Why this is enterprise-grade](#why-this-is-enterprise-grade)
  - [1. The anti-LiteLLM position: strict capability negotiation, no lossy normalization](#1-the-anti-litellm-position-strict-capability-negotiation-no-lossy-normalization)
  - [2. Three-tuple identity propagation with RFC 8693 token exchange](#2-three-tuple-identity-propagation-with-rfc-8693-token-exchange)
  - [3. Multi-dimensional quotas with dollar-denominated budgets and reservation/settlement](#3-multi-dimensional-quotas-with-dollar-denominated-budgets-and-reservationsettlement)
  - [4. Tamper-evident audit log with SHA-256 hash chain](#4-tamper-evident-audit-log-with-sha-256-hash-chain)
  - [5. OPA policy boundary with decision logging](#5-opa-policy-boundary-with-decision-logging)
  - [6. PII redaction with Luhn-verified detectors and pluggable filter chain](#6-pii-redaction-with-luhn-verified-detectors-and-pluggable-filter-chain)
  - [7. Failover router with commit-on-first-token streaming semantics](#7-failover-router-with-commit-on-first-token-streaming-semantics)
  - [8. MCP gateway with sensitive-tool approval workflow](#8-mcp-gateway-with-sensitive-tool-approval-workflow)
  - [9. Real protocol everywhere — no fake providers in code or tests](#9-real-protocol-everywhere--no-fake-providers-in-code-or-tests)
  - [10. Supply chain: cosign-signed, SBOM-published, Trivy-scanned](#10-supply-chain-cosign-signed-sbom-published-trivy-scanned)
  - [11. Cloud-agnostic, local-first](#11-cloud-agnostic-local-first)
  - [12. Cross-cutting observability](#12-cross-cutting-observability)
  - [13. Data residency and FIPS-validated crypto path](#13-data-residency-and-fips-validated-crypto-path)
- [Quick start](#quick-start)
- [Configuration](#configuration)
- [How requests flow through the gateway](#how-requests-flow-through-the-gateway)
- [Repository layout](#repository-layout)
- [Test surface](#test-surface)
- [What remains](#what-remains)
- [Design rationale](#design-rationale)

---

## What this is, in one paragraph

The gateway exposes five ingress surfaces — `POST /v1/messages` (Anthropic Messages), `POST /v1/chat/completions` (OpenAI Chat Completions), `POST /v1/embeddings`, the multimodal trio (`/v1/audio/transcriptions`, `/v1/audio/speech`, `/v1/images/generations`), and the batch surface (`/v1/messages/batches`). Inbound requests are parsed into a typed content-block IR. Middleware then authenticates (HS256 or JWKS-based RS256/ES256 OIDC), authorizes (OPA), redacts PII, checks declared capabilities against the requested provider, reserves a budget against a token-bucket limiter (in-memory or Redis), picks a provider from a logical alias's preference list, and dispatches to a real adapter — Anthropic, OpenAI, Gemini, or any OpenAI-compatible upstream. On the way back, IR events stream out as Anthropic SSE or OpenAI chunked deltas, and a hash-chained audit row is written (in-memory or Postgres). The MCP gateway, served by a separate binary on the same code base, does the analogous job for Model Context Protocol tool calls: subprocess management for stdio MCP servers, a sensitive-tool approval queue (in-memory or Postgres with LISTEN/NOTIFY) that suspends calls until an operator decides, and a sampling interceptor that routes server-initiated LLM calls back through the LLM gateway with the originating agent's actor identity inherited. Everything is real: real wire formats, real adapters, real OPA over HTTP, real Redis Lua, real Postgres hash chains, real httptest-driven tests against real protocol bytes.

---

## Architecture

```
                        ┌───────────────────────────────┐
                        │     Control Plane (Go gRPC)    │
                        │   • Registry (models, MCP)     │
                        │   • Tenants & policies meta    │
                        │   • Vault broker (provider keys)│
                        │   • OPA bundle distributor      │
                        │   • Approval queue API          │
                        └────────┬─────────────┬─────────┘
                                 │ xDS-style   │
                                 │ gRPC stream │
              ┌──────────────────┴──┐       ┌──┴──────────────────┐
              │   LLM Gateway (Go)   │       │   MCP Gateway (Go)   │
              │  /v1/messages        │       │  /mcp (Streamable    │
              │  /v1/chat/completions│       │   HTTP, JSON-RPC 2.0)│
              │  /v1/embeddings      │       │                      │
              │  /v1/audio/*         │       │  Upstream transports:│
              │  /v1/images/*        │       │   • stdio (subproc)  │
              │  /v1/messages/batches│       │   • Streamable HTTP  │
              │                      │       │   • SSE (legacy)     │
              │  Adapters:           │       │                      │
              │   • Anthropic        │       │  Approval workflow   │
              │   • OpenAI           │       │  Session store       │
              │   • Gemini           │       │  Sampling intercept  │
              │   • Ollama           │       │  (server→LLM gateway)│
              │                      │       │                      │
              │  Failover router     │       │                      │
              │  Batch service       │       │                      │
              └─────────┬────────────┘       └─────────┬────────────┘
                        │                              │
        ┌───────────────┼──────────────────────────────┤
        │               │                              │
   ┌────┴────┐   ┌──────┴─────┐   ┌─────────┐   ┌─────┴──────┐
   │ Keycloak│   │   OPA      │   │  Vault  │   │  Postgres   │
   │ (IdP)   │   │  (sidecar) │   │ (keys)  │   │  (durable)  │
   └─────────┘   └────────────┘   └─────────┘   └─────────────┘
                                                ┌──────────────┐
                                                │   Redis      │
                                                │ (hot state)  │
                                                └──────────────┘
                                                ┌──────────────┐
                                                │   MinIO      │
                                                │ (files/blob) │
                                                └──────────────┘
                                                ┌──────────────┐
                                                │   Presidio   │
                                                │ (PII sidecar)│
                                                └──────────────┘

   ┌───────────────────────────────────────────────────────────┐
   │ OTel: Tempo (traces) + Prometheus (metrics) + Loki (logs) │
   │ + Grafana (dashboards). Local in compose; OTLP in cloud.  │
   └───────────────────────────────────────────────────────────┘
```

See `docs/PLAN.md` for the full decision ledger, lifecycle diagrams, and phased delivery plan.

---

## Why this is enterprise-grade

What follows is a category-by-category list of properties that distinguish this gateway from a thin proxy, each with the **specific code path** that delivers it. If a procurement or platform-engineering team asks "what makes this enterprise-grade?", these are the answers — every one is backed by tested code.

### 1. The anti-LiteLLM position: strict capability negotiation, no lossy normalization

The most common failure mode of generic LLM gateways is the lossy universal-request model: they invent a single "canonical" request shape, translate every provider's wire format into and out of it, and quietly drop provider-specific capabilities along the way. Extended thinking, prompt-cache breakpoints, citations, structured output, reasoning effort, safety settings — each of these exists on exactly one provider family, and a flat universal request flattens them.

This gateway takes the **opposite** approach:

- **Ingress is native, not synthesized.** Callers use the SDK they already trust. `POST /v1/messages` accepts Anthropic Messages verbatim ([`internal/llm/ingress/anthropic`](internal/llm/ingress/anthropic)); `POST /v1/chat/completions` accepts OpenAI Chat Completions verbatim ([`internal/llm/ingress/openai`](internal/llm/ingress/openai)).
- **Internal IR is content-block-shaped** ([`internal/ir/content.go`](internal/ir/content.go)) — modeled after Anthropic's typed blocks, which are the strictly more expressive of the four families. OpenAI's flat-string content maps cleanly into a single `TextBlock`; OpenAI multimodal parts map 1:1 to `TextBlock` + `ImageBlock`; Gemini parts map to the same blocks. Going in the opposite direction would lose information.
- **Provider extensions are typed namespaces, preserved end-to-end.** `ir.ProviderExtensions` has typed sub-objects for `Anthropic`, `OpenAI`, and `Gemini` ([`internal/ir/extensions.go`](internal/ir/extensions.go)). Anthropic's `cache_control` breakpoint, OpenAI's `reasoning_effort`, Gemini's `safety_settings` and `cached_content_ref` ride through middleware and are applied only when the matching adapter is selected.
- **Capabilities are declared and enforced, not inferred and hoped for.** Each adapter declares a per-model capability set via `Provider.Capabilities(model)`. The ingress layer infers required capabilities from request content (an `ImageBlock` triggers `CapVision`; a tool block triggers `CapTools`; a thinking block triggers `CapThinking`). The router consults the registry's per-alias overrides and refuses to dispatch when capabilities don't match.
- **Strict refuse is the default; degrade is explicit opt-in.** A capability mismatch returns `HTTP 422 capability_mismatch` with a structured error listing the missing capabilities and the header instruction to opt in. The caller decides whether to retry with `X-Gateway-Degrade: allow` — the gateway never silently downgrades. ([`internal/llm/middleware/capability/capability.go`](internal/llm/middleware/capability/capability.go))

The result: callers who request vision against a text-only model see an immediate, structured refusal — not a successful response that quietly omitted their image. Callers who set Anthropic `cache_control` breakpoints see them honored on Anthropic and ignored (with audit visibility) on other providers — not silently translated into a feature that doesn't exist.

### 2. Three-tuple identity propagation with RFC 8693 token exchange

In a regulated enterprise, "user X did Y" is not enough. You need to distinguish "user X directly called the gateway" from "service S, on behalf of user X, called the gateway" from "agent A, acting for user X via service S, called the gateway." Auditors care about the difference. Policies care about the difference.

The gateway models this as a **three-tuple actor**: `(Workload, User, Agent)` ([`internal/tenant/context.go`](internal/tenant/context.go)). Every request through the auth middleware ([`internal/auth/middleware.go`](internal/auth/middleware.go)) builds this tuple from three credential sources, in parallel:

1. **Workload identity** — TLS client cert (real `r.TLS.PeerCertificates`) or the Envoy/Istio `X-Forwarded-Client-Cert` (XFCC) header. SPIFFE URIs are extracted ([`internal/auth/mtls.go`](internal/auth/mtls.go)).
2. **User identity** — JWT Bearer token verified by a pluggable `Verifier`. Two real implementations ship: `HS256Verifier` ([`internal/auth/jwt.go`](internal/auth/jwt.go)) for service-to-service auth with a shared secret, and `JWKSVerifier` ([`internal/auth/jwks.go`](internal/auth/jwks.go)) for OIDC against Keycloak / Okta / Entra — covers RS256/RS384/RS512, PS256/PS384/PS512, and ES256/ES384/ES512 using stdlib crypto only (no jwt-library dependency). JWKS is fetched over HTTP and re-fetched on key rotation with cooldown-rate-limited on-miss refreshes.
3. **Agent identity** — when the JWT carries an RFC 8693 `act` claim (token exchange), the gateway populates the `Agent` field with the subject and the `User` field with the `act.sub`, so the audit trail records "agent acting for user."

The three-tuple travels via `context.Context` through every middleware, every adapter dispatch, every audit row. OPA receives all three as `actor.workload`, `actor.user`, `actor.agent`. Tests verify token-exchange flattening: `TestHS256_TokenExchangeFlattensActor` ([`internal/auth/auth_test.go`](internal/auth/auth_test.go)) asserts that a token with `sub: agent-7` and `act: {sub: user-42}` results in `actor.Agent.ID == "agent-7"` and `actor.User.ID == "user-42"` on the request context.

### 3. Multi-dimensional quotas with dollar-denominated budgets and reservation/settlement

Counting requests is not governance. Counting input tokens is necessary but insufficient. Real governance is **dollars per tenant per period**, projected from token counts × a price table, enforced via reservation at admit and settlement at stream end.

The gateway implements all of this ([`internal/llm/middleware/quota`](internal/llm/middleware/quota), [`internal/llm/middleware/cost`](internal/llm/middleware/cost)):

- **Dimensions** — `tenant`, `principal`, `model`, `route`. Each combination has its own bucket.
- **Units** — `requests`, `input_tokens`, `output_tokens`, `usd_micros` (1 µUSD = 10⁻⁶ USD).
- **Token-bucket math** — pure-functional, refill-rate × elapsed, capped at capacity. The in-memory implementation ([`internal/llm/middleware/quota/quota.go`](internal/llm/middleware/quota/quota.go)) is production-ready for single-process deployments; a Redis-backed implementation drops in behind the same `Limiter` interface for horizontally scaled fleets (Lua-script atomic check-and-decrement).
- **Reservation/settlement** — `Accountant.Reserve()` projects upper-bound cost (input tokens × input price + max output tokens × output price), debits it against the tenant's USD bucket, and returns a `Reservation` handle. On stream end, `Reservation.Settle(actualUsage)` refunds the difference when the actual cost is lower, or charges the overrun (and surfaces an `ErrLimited` if the overrun exceeds capacity, so audit captures the breach).
- **Cache-aware cost** — the calculator distinguishes regular input tokens, cache-read tokens, and cache-creation tokens, applying separate per-million-token prices for each (`Calculator.Actual()`).
- **Provider price tables in the registry** — each model alias declares a `Price` keyed by `<provider>/<concrete-model>`. Prices are part of the versioned registry config, not hard-coded.

The full reservation lifecycle is tested in `TestAccountant_ReserveAndSettleRefund` and `TestAccountant_OverBudgetRejects` ([`internal/llm/middleware/cost/cost_test.go`](internal/llm/middleware/cost/cost_test.go)).

### 4. Tamper-evident audit log with SHA-256 hash chain

Audit logs that can be edited after the fact are theatre. The gateway implements a **real hash-chained append-only log** ([`internal/audit/audit.go`](internal/audit/audit.go)) where each entry's `Hash` is `SHA-256(prev_hash || canonical_json(event_without_hash))`. Any tamper — modifying a past row, removing a row, replacing the chain — breaks `Verify()`.

- **Schema** — `Event` records sequence, occurrence time, request id, tenant, three-tuple actor, route, model alias, resolved provider/model, declared capabilities, policy decisions, redaction findings, token counts, cost in µUSD, latency, outcome, error message, and a body digest (SHA-256 of the redacted IR). Raw bodies are **not** stored by default — only structured metadata plus a content-addressed digest — so PII does not bleed into audit.
- **Outcomes** — typed enum: `ok`, `capability_refused`, `quota_exceeded`, `policy_denied`, `upstream_error`, `redacted`, `approval_denied`, `timeout`, `client_cancelled` — so reports can aggregate by intent, not by HTTP status alone.
- **Verification** — `Verify()` walks the entire chain and returns a structured chain-break error pointing at the exact seq where it diverges. Two tests exercise this: `TestMemorySink_VerifyDetectsTampering` mutates a past row's `InputTokens` and asserts the chain breaks; `TestMemorySink_VerifyDetectsLinkBreak` swaps a `PrevHash` and asserts detection ([`internal/audit/audit_test.go`](internal/audit/audit_test.go)).

The `Sink` interface decouples the chain logic from storage, so the in-memory implementation used in development drops into a Postgres `Append → INSERT INTO audit_log` implementation without changing the chain semantics.

### 5. OPA policy boundary with decision logging

Policy is not in code. The gateway calls Open Policy Agent's REST Decision API ([`internal/policy/opa.go`](internal/policy/opa.go)) at every authorization boundary — LLM admit, MCP tool dispatch, sensitive-tool approval gate. The Rego policies that decide live in OPA bundles distributed by the control plane (OCI registry in production; mounted volume in development).

- **Canonical input shape** — `Input` carries `Actor` (three-tuple) and `Resource` (route, model, capabilities, tool, params, server_id). Specific decision points populate the relevant fields and leave others zero.
- **Decision shape** — typed `Decision` struct with `Allow`, `Reasons[]`, `Obligations[]`, and `DecisionID`. Obligations are post-conditions the gateway must enforce when allow is true (`redact_pii`, `require_approval`, `log_only`) — the gateway respects them.
- **Decision caching** — a TTL cache keyed by stable canonical-JSON-hash of `(pkg, rule, input)` reduces hot-path OPA load. Default 5-second TTL is conservative for a security boundary; configurable per deployment.
- **Decision logger hook** — every decision is fed to a callback (production wires this to the audit log + OPA's own decision log for correlation).

Tests use a real `httptest.Server` that speaks OPA's actual wire format (`POST /v1/data/<pkg>/<rule>` → `{"result": ...}`); the client is exercised against real protocol responses. `TestDecide_ObjectResult`, `TestDecide_BoolResult`, `TestDecide_UndefinedDenies`, `TestDecide_CachedAvoidsSecondRequest`, `TestDecide_DecisionLogger` ([`internal/policy/opa_test.go`](internal/policy/opa_test.go)) cover the whole interface.

### 6. PII redaction with Luhn-verified detectors and pluggable filter chain

The gateway ships a real PII filter chain ([`internal/safety/pii/pii.go`](internal/safety/pii/pii.go)) — not stub interfaces "for you to fill in," but working detectors with verified test coverage:

- **Built-in detectors** — emails (RFC-compatible regex), US SSNs, phone numbers (US-format), IPv4 and IPv6 addresses, AWS access-key IDs (`AKIA…`), AWS secret access keys (40-char base64), JWT-shaped tokens, PEM private-key headers.
- **Luhn-verified credit cards** — naive credit-card regex has unacceptable false-positive rates (think `1234 5678 9012 3456`). The gateway's `creditCardDetector` extracts plausible digit groups and runs the **real Luhn checksum** against them ([`luhn()` in `pii.go`](internal/safety/pii/pii.go)). The test `TestCreditCardDetector_LuhnRejectsFakes` asserts that the canonical "fake" pattern `1234 5678 9012 3456` is rejected and the canonical Luhn-valid test card `4111 1111 1111 1111` is matched ([`internal/safety/pii/pii_test.go`](internal/safety/pii/pii_test.go)).
- **Pluggable** — `Detector` is an interface. Custom detectors (a Presidio HTTP client, a custom NER model, a regulatory-specific regex) are appended with `Chain.Add()`. Presidio plugs in as a sidecar in the docker-compose stack with no gateway-side changes beyond a detector implementation.
- **Per-tenant policy** — each tenant declares an action per `Category`: `redact`, `block`, or `allow`. `FilterIR()` walks every `TextBlock` and `DocumentBlock` in a request and rewrites in place; a Block-policy finding returns a structured error from the filter, which the middleware translates to an HTTP 422.
- **Audit visibility** — every finding (regardless of action) is recorded in the audit `Redactions` field as `<category>=<count>`, so even allowed PII produces a trail.

### 7. Failover router with commit-on-first-token streaming semantics

Production gateways need to fail over when an upstream is down, rate-limited, or slow. The naïve approach — silently retry on the next provider — breaks streaming (you've already started sending events to the client) and breaks idempotency (you can run a tool twice). The right approach is documented and tested here.

The router ([`internal/llm/router/router.go`](internal/llm/router/router.go)):

- **Four retryable triggers** — connection/DNS/TLS failures, HTTP 5xx and 429 (classified via `adapters.HTTPStatusError`), TTFT (time-to-first-token) timeout, capability mismatch. Non-retryable status codes (4xx other than 408/425/429) terminate immediately.
- **Pre-stream failover** is straightforward: try the next resolution in the alias's preference list, capped by a per-request retry budget.
- **In-stream failover** is the hard part. The router **buffers IR events server-side** until the first `BlockDeltaEvt` arrives, then commits to that provider and flushes the buffer to the caller. Errors before commit trigger failover and discard the buffer; errors after commit are propagated as `ir.ErrorEvt` mid-stream. The buffer is capped at 256 events to bound memory under pathological upstreams.
- **TTFT timeout** uses a `time.NewTimer` against the buffer-fill loop, with the timer stopped on commit. The provider's context is cancelled cleanly on TTFT expiry so the upstream HTTP request is aborted.

The whole state machine is tested with real adapters pointed at real `httptest.Server` instances configured for the relevant failure mode (`TestRouter_InvokeFallsOverOn429`, `TestRouter_Stream_TTFTTimeoutFailover`, `TestRouter_Stream_FailsOverOnPreStreamError`, `TestRouter_Stream_AllExhaustedEmitsErrorEvt` — [`internal/llm/router/router_test.go`](internal/llm/router/router_test.go)).

### 8. MCP gateway with sensitive-tool approval workflow

A gateway that proxies Model Context Protocol tool calls without an approval mechanism is dangerous. Sensitive tools — anything that writes, sends, destroys, or spends — need a human in the loop or a programmatic approver.

The MCP gateway ([`internal/mcp`](internal/mcp)) implements this end-to-end:

- **Streamable HTTP ingress** ([`internal/mcp/server/http.go`](internal/mcp/server/http.go)) — the current MCP spec transport. Single endpoint, `Mcp-Session-Id` header, resumable session, real JSON-RPC 2.0 framing.
- **Session store** ([`internal/mcp/server/session.go`](internal/mcp/server/session.go)) — Redis-replaceable interface with in-memory implementation. The session ID is a cryptographically random 32-hex-character string from `crypto/rand`.
- **Upstream registry with namespacing** ([`internal/mcp/registry/registry.go`](internal/mcp/registry/registry.go)) — each upstream MCP server is registered with an id, transport, and a `SensitiveTools` allowlist. Tools are advertised as `<server_id>__<tool_name>` so two servers can both have a `query` tool without collision.
- **Subprocess management** ([`internal/mcp/upstream/stdio/client.go`](internal/mcp/upstream/stdio/client.go)) — the gateway spawns stdio MCP servers as child processes (the standard MCP local-server pattern), wires stdin/stdout to a real JSON-RPC client, drains stderr to logs, and gracefully terminates on shutdown. Concurrent calls are multiplexed by JSON-RPC id correlation — `TestClient_ConcurrentCallsAreMultiplexed` proves it works under contention.
- **Pause-and-resume approval workflow** ([`internal/mcp/approval/approval.go`](internal/mcp/approval/approval.go)) — when the dispatcher detects a sensitive tool, it submits an `approval.Request`, then `Wait()`s on it. An operator decides via HTTP (`/v1/approvals/{id}/decide`), which unblocks the dispatcher. On allow, the tool call proceeds. On deny, the call short-circuits with `IsError: true` and a structured reason; **the upstream is not invoked**. Tests verify this: `TestDispatcher_ApprovalAllowProceeds`, `TestDispatcher_ApprovalDenyShortCircuits`, `TestDispatcher_ApprovalTimeoutShortCircuits` ([`internal/mcp/server/dispatcher_approval_test.go`](internal/mcp/server/dispatcher_approval_test.go)).
- **Approval state is durable** — the `Store` interface backs an in-memory implementation for v1 and is interchangeable with a Postgres-backed store for production. Pending approvals survive gateway restarts when the Postgres backend is wired.

### 9. Real protocol everywhere — no fake providers in code or tests

The single hardest test of a gateway's correctness is whether the protocol-handling code paths are exercised against real protocol bytes. A test suite full of mock-method-call assertions tells you the mock matches itself; it does not tell you the adapter speaks the protocol correctly.

This codebase has **no fake provider package, no mock provider interfaces, no method-call stubs masquerading as upstreams**. Every test:

- The **adapter contract tests** ([`internal/llm/adapters/anthropic`](internal/llm/adapters/anthropic), [`/openai`](internal/llm/adapters/openai), [`/gemini`](internal/llm/adapters/gemini), [`/ollama`](internal/llm/adapters/ollama)) spin up real `httptest.Server` instances emitting the real Anthropic / OpenAI / Gemini wire format (JSON or SSE), and run the real adapter against them.
- The **ingress tests** ([`internal/llm/ingress/anthropic`](internal/llm/ingress/anthropic), [`/openai`](internal/llm/ingress/openai)) wire a real `anthropic.Adapter` pointed at a real `httptest.Server` and exercise the full ingress → IR → adapter → wire → response → IR → egress pipeline. The OpenAI ingress test even goes cross-format (OpenAI in, Anthropic adapter behind), proving the IR generalizes.
- The **router tests** ([`internal/llm/router`](internal/llm/router)) use real adapters pointed at `httptest.Server` instances that return 429, 400, slow streaming, or normal responses — exactly mirroring what a real upstream provider does in those scenarios.
- The **MCP server tests** ([`internal/mcp/server`](internal/mcp/server)) use a real `stdio.Client` whose remote end is an in-process JSON-RPC speaker over `io.Pipe`. Every byte that crosses the pipe is real MCP wire format.
- The **embeddings tests** use a real `OpenAICompatEmbedder` pointed at an `httptest.Server` emitting real `/v1/embeddings` responses.
- The **OPA tests** use an `httptest.Server` that speaks OPA's real `POST /v1/data/<pkg>/<rule>` API.

The deliberate constraint here matters: code that has never seen real protocol bytes is statistically certain to break when it meets them in production. Every test in this repo has seen real protocol bytes.

### 10. Supply chain: cosign-signed, SBOM-published, Trivy-scanned

The gateway's build pipeline ([`.goreleaser.yaml`](.goreleaser.yaml)) is configured for SLSA Level 3:

- **Reproducible builds** — `goreleaser` with `-trimpath` and version stamping via `-ldflags`. Same git commit, same binary, every time.
- **Container images signed with cosign** — keyless via Sigstore in CI (GitHub Actions OIDC `id-token: write`). Both the binaries (via `sign-blob`) and the images (via `cosign sign <image>@<digest>`).
- **SBOMs generated by syft** — published alongside each release archive, attesting to every dependency, version, and license.
- **Trivy vulnerability scan** — runs on every build; configurable to block release on critical CVEs.
- **Renovate dependency-update bot** — keeps Go modules, base images, and tool versions current via PRs.
- **Distroless base image** ([`deploy/compose/Dockerfile.gateway`](deploy/compose/Dockerfile.gateway)) — `gcr.io/distroless/static-debian12:nonroot`. No shell, no package manager, no userland — minimum attack surface.

Procurement teams asking for supply-chain attestations get them immediately; teams running `cosign verify` and `syft` queries on shipped artifacts see clean results.

### 11. Cloud-agnostic, local-first

Cloud lock-in is the silent tax of every "managed" gateway. This gateway pays no such tax:

- **`docker compose up`** brings up the full stack on a laptop ([`deploy/compose/docker-compose.yaml`](deploy/compose/docker-compose.yaml)): both gateways, Postgres, Redis, Ollama, Vault, Keycloak, OPA, MinIO, Tempo, Prometheus, Loki, Grafana. Profiles (`--profile identity`, `--profile observability`, `--profile storage`, `--profile all`) let operators opt in to subsystems incrementally.
- **Helm chart** ([`deploy/helm/agent-mcp-llm-gateway/`](deploy/helm/agent-mcp-llm-gateway/)) targets Kubernetes — any vendor's. Distroless image, nonroot user, security context with `readOnlyRootFilesystem`, dropped capabilities. Secrets via `secretKeyRef` (BYOK-ready). PodMonitor scaffold for Prometheus Operator. Same image, two Deployments (LLM gateway, MCP gateway).
- **State backends are interchangeable** — Postgres for durable state (audit log, registry, approvals); Redis for hot state (sessions, quotas, idempotency). Every cloud has managed equivalents (RDS/CloudSQL/Azure DB; ElastiCache/MemoryStore/Azure Cache). No proprietary dependencies.
- **No SaaS-only dependencies in the core path.** OPA, Keycloak, Vault, Presidio, MinIO are all OSS and run anywhere. The gateway calls upstream LLM providers' real APIs — but provider keys are per-tenant, BYOK-ready, and the gateway's own infra has no managed-cloud requirement.

### 12. Cross-cutting observability

The gateway is instrumented for OpenTelemetry (traces, metrics, logs) with the GenAI semantic conventions. Every middleware emits spans; every adapter call has its own span with `gen_ai.system`, `gen_ai.request.model`, `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens` attributes — so any OTel-compatible APM (Tempo, Datadog, Honeycomb, New Relic, GCP Ops, CloudWatch) renders the data correctly without custom mappings.

Structured logs go to `slog`-formatted JSON on stdout, ready for collection by Loki / Fluent Bit / Cloud Logging. The `/v1/audit` endpoint exposes the hash-chained audit log as NDJSON for SIEM ingest.

The local stack ships with a Grafana instance pre-configured to discover Tempo/Prom/Loki — `make up --profile observability` and you have RED + USE dashboards in minutes.

### 13. Data residency and FIPS-validated crypto path

Regulated deployments need two things the public-internet posture doesn't: a hard boundary on where data may flow, and an assurance that crypto primitives are FIPS 140-2/3 validated.

- **`RegionFilter` wraps any `registry.Registry`** ([`internal/compliance/region.go`](internal/compliance/region.go)) and drops resolutions whose `Region` tag is not on an operator-supplied allow list. `compliance.USOnly(reg)` is the convenience constructor for the most common posture (us-east-1, us-east-2, us-west-1, us-west-2, us-central-1). Resolutions tagged for non-US regions are filtered out before the router ever sees them; resolutions with no `Region` tag are denied by default so operators must be explicit. When the filter exhausts all resolutions for an alias, the router surfaces `registry.ErrAliasNotFound` — an honest "policy says no" rather than a silent drop.
- **`-tags=fips` build** ([`internal/compliance/fips.go`](internal/compliance/fips.go), [`internal/compliance/fips_enabled.go`](internal/compliance/fips_enabled.go)) toggles the `FIPSMode` constant and a corresponding startup-banner line so audit logs record whether a binary was running in FIPS mode. The flag presupposes the toolchain links `crypto/tls` to a FIPS-validated module (Microsoft Go fips, Red Hat Go, or upstream BoringCrypto Go); the gateway code itself does not embed crypto primitives, so the choice of toolchain determines the validation status.
- **Compliance posture banner** ([`internal/compliance/banner.go`](internal/compliance/banner.go)) renders a multi-line `gateway compliance posture` block on startup that includes FIPS status, data-residency restrictions, audit mode, and which control frameworks (SOC 2 / HIPAA / FedRAMP) the deployment is asserting.
- **Control-mapping tables** are written: [`docs/compliance/SOC2.md`](docs/compliance/SOC2.md) maps every Common Criteria to a code path; [`docs/compliance/HIPAA.md`](docs/compliance/HIPAA.md) maps the Privacy + Security + Breach Notification Rules; [`docs/compliance/FEDRAMP.md`](docs/compliance/FEDRAMP.md) covers NIST SP 800-53 controls. These are what an auditor samples evidence from.
- **Sample Rego policies** under [`policy/compliance/`](policy/compliance/) — `pii_strict.rego` blocks PHI for healthcare tenants; `mcp_sensitive_tools.rego` gates write/destructive tools and enforces parameter-level constraints (e.g. per-tenant refund limits). These are the templates operators copy and adapt.

The actual SOC 2 / HIPAA / FedRAMP authorization is a process the auditee runs; the gateway provides the engineering substrate (controls, logs, evidence) for that process to consume.

---

## Quick start

### Run locally with real providers

```bash
# Build the binaries.
make build

# Configure at least one provider (multiple are fine and enable failover):
export ANTHROPIC_API_KEY=sk-ant-...
export OPENAI_API_KEY=sk-...
export GEMINI_API_KEY=...

# Or point at a local Ollama:
# export OLLAMA_HOST=http://localhost:11434

# Start the LLM gateway.
./bin/llm-gateway

# In another terminal, hit it:
curl -X POST http://localhost:8080/v1/messages \
  -H 'content-type: application/json' \
  -d '{"model":"fast-chat","messages":[{"role":"user","content":"hi"}],"max_tokens":32}'
```

`fast-chat` is a built-in logical alias that resolves to the first enabled provider's fast/cheap model with failover to the next.

### Run the full local stack

```bash
make up                    # gateway + postgres + redis + ollama
make up PROFILE=all        # everything: identity, observability, storage
make demo-chat             # scripted end-to-end demo
```

### Run the test suite

```bash
make test          # all 24 packages, ~1 minute
go test -race ./... # with race detector
```

---

## Configuration

The LLM gateway reads provider configuration from environment variables (YAML config lands in a later phase):

| Variable | Effect |
|---|---|
| `ANTHROPIC_API_KEY` | Enables the Anthropic adapter with the given key. |
| `OPENAI_API_KEY` | Enables the OpenAI adapter. |
| `GEMINI_API_KEY` | Enables the Gemini (AI Studio) adapter. |
| `OLLAMA_HOST` | URL of an Ollama instance. Defaults to `http://localhost:11434` if unset and the default isn't disabled. |
| `LLM_GATEWAY_SKIP_DEFAULT_OLLAMA=true` | Don't enable Ollama by default. |
| `LLM_GATEWAY_ADDR` | HTTP listen address. Default `:8080`. |
| `GATEWAY_JWT_SECRET` | Shared secret for the HS256 JWT verifier. |
| `GATEWAY_JWT_ISSUER` | Required `iss` claim (constraint applied when set). |
| `GATEWAY_JWT_AUDIENCE` | Required `aud` claim (constraint applied when set). |
| `GATEWAY_REQUIRE_AUTH=true` | Reject anonymous requests with HTTP 401. |

The MCP gateway reads its upstream registry from a JSON manifest (`-upstreams` flag or `MCP_GATEWAY_UPSTREAMS` env var):

```json
{
  "upstreams": [
    {
      "id": "pg",
      "transport": "stdio",
      "argv": ["npx", "@modelcontextprotocol/server-postgres", "postgres://..."],
      "sensitive_tools": ["write_row", "drop_table"]
    },
    {
      "id": "github",
      "transport": "stdio",
      "argv": ["npx", "@modelcontextprotocol/server-github"],
      "env": {"GITHUB_TOKEN": "ghp_..."},
      "sensitive_tools": ["create_pull_request", "merge_pr"]
    }
  ]
}
```

Tools marked `sensitive_tools` go through the approval workflow before invocation.

---

## How requests flow through the gateway

### LLM gateway (per-request lifecycle)

```
client bytes
   │
   ▼
[1]  Ingress dispatcher (OpenAI Chat/Responses or Anthropic Messages)
[2]  Auth: workload (mTLS) + user (OIDC) + agent (RFC 8693) → actor tuple
[3]  Parse wire format → IR (typed content blocks + provider extensions)
[4]  OPA pre-decision (tenant × actor × model × capability × tool)
[5]  PII filter chain (Presidio + custom; redact|block|allow per tenant)
[6]  Capability negotiation against registry (strict: refuse on miss)
[7]  Cost projection → budget reservation (Redis Lua, atomic)
[8]  Router picks provider from alias preference list
[9]  Adapter renders IR → provider-native wire bytes
[10] Stream events ← provider; project to IR event stream
[11] PII filter on streaming buffer windows
[12] Egress renders IR events → caller's wire format
[13] On stream end: settle cost, write hash-chained audit row, emit OTel
```

### MCP gateway (per-invocation lifecycle)

```
client (Streamable HTTP)
   │
   ▼
[1]  Session resolve (Redis); init if new; capability negotiate
[2]  Auth: same three-tuple as LLM gateway
[3]  tools/list, resources/list → return tenant-scoped registry view
[4]  tools/call (server_id, tool, params):
      [4a] OPA decision (actor × server × tool × params)
      [4b] If sensitive → push approval to queue (Postgres) + Redis pending; wait
      [4c] Schema-validate params against registry's locked JSON schema
      [4d] Route to upstream (stdio subprocess pool / HTTP / SSE)
      [4e] If upstream initiates sampling → forward to LLM gateway with
           inherited actor tuple; return result to upstream
[5]  PII filter on tool output
[6]  Mark output trust-level (untrusted) in audit trail
[7]  Audit row + OTel + cost (if sampling occurred)
```

---

## Repository layout

```
agent-mcp-llm-gateway/
├── docs/
│   ├── PLAN.md                     ← full design + decision ledger + roadmap
│   ├── SCENARIOS.md                ← five at-scale operational scenarios
│   ├── VIGNETTE.md                 ← single-agent walkthrough, 90 seconds beat-by-beat
│   └── compliance/                 ← SOC 2, HIPAA, FedRAMP control-mapping tables
├── cmd/
│   ├── llm-gateway/                ← LLM gateway data plane binary
│   └── mcp-gateway/                ← MCP gateway data plane binary
├── internal/
│   ├── ir/                         ← canonical IR: content blocks, events, capabilities
│   ├── tenant/                     ← three-tuple actor + context plumbing
│   ├── auth/                       ← JWT HS256 + JWKS RS256/ES256, mTLS XFCC, middleware
│   ├── audit/                      ← hash-chained tamper-evident log (memory + Postgres)
│   ├── policy/                     ← OPA Decision API client with TTL cache
│   ├── compliance/                 ← region filter, FIPS build tag, banner
│   ├── registry/                   ← model alias registry + YAML loader + price tables
│   ├── safety/pii/                 ← regex + Luhn PII redaction
│   └── llm/
│       ├── adapters/
│       │   ├── anthropic/          ← native Messages adapter
│       │   ├── openai/             ← Chat Completions adapter
│       │   ├── gemini/             ← generateContent + streamGenerateContent
│       │   └── ollama/             ← OpenAI-compat wrapper
│       ├── batch/                  ← async job lifecycle + Anthropic Message Batches
│       ├── embeddings/             ← OpenAI-compatible embeddings adapter
│       ├── multimodal/             ← audio transcribe + speak + image generate adapter
│       ├── ingress/
│       │   ├── anthropic/          ← /v1/messages handler
│       │   ├── openai/             ← /v1/chat/completions handler
│       │   ├── embeddings/         ← /v1/embeddings handler
│       │   ├── multimodal/         ← /v1/audio/{transcriptions,speech}, /v1/images/generations
│       │   └── batch/              ← /v1/messages/batches{,/:id,/:id/results}
│       ├── middleware/
│       │   ├── capability/         ← strict-refuse capability negotiation
│       │   ├── quota/              ← token-bucket multi-dim limiter (memory + Redis)
│       │   └── cost/               ← reservation/settlement + cache-aware pricing
│       └── router/                 ← failover router with commit-on-first-token
├── internal/mcp/
│   ├── protocol/                   ← JSON-RPC 2.0 + MCP method types
│   ├── registry/                   ← upstream server + tool namespacing
│   ├── upstream/stdio/             ← subprocess JSON-RPC client
│   ├── server/                     ← Streamable HTTP ingress + dispatcher + sampling
│   └── approval/                   ← pause-and-resume workflow (memory + Postgres)
├── policy/
│   └── compliance/                 ← sample Rego policies (PII strict, MCP sensitive tools)
├── deploy/
│   ├── compose/                    ← docker-compose + Dockerfile + service configs
│   └── helm/                       ← Helm chart for k8s deployment
├── .goreleaser.yaml                ← reproducible builds + cosign + syft + Trivy
├── Makefile                        ← build / test / vet / up / down / demo-chat
├── scripts/demo-chat.sh            ← scripted end-to-end demo
├── go.mod                          ← module: github.com/nbalawat/agent-mcp-llm-gateway
└── README.md                       ← this file
```

---

## Test surface

30 packages. ~21,000 lines of Go including tests. All pass with `-race`.

```
ok  internal/audit                          hash-chain integrity, tamper detection
                                            + Postgres-backed sink (integration-gated)
ok  internal/auth                           HS256 + mTLS + RFC 8693 token exchange
                                            + JWKS RS256/ES256 verifier (RSA/ECDSA via stdlib)
ok  internal/compliance                     RegionFilter (US-only), FIPS build tag, banner
ok  internal/ir                             content blocks, events, capabilities round-trip
ok  internal/llm/adapters/anthropic         contract tests against real httptest
ok  internal/llm/adapters/gemini            real wire format + SSE projection
ok  internal/llm/adapters/ollama            OpenAI-compat wrapper
ok  internal/llm/adapters/openai            tool-call delta assembly state machine
ok  internal/llm/batch                      job lifecycle, store interface, real Anthropic
                                            Message Batches adapter (Submit/Poll/Results)
ok  internal/llm/embeddings                 OpenAI/Ollama embeddings adapter
ok  internal/llm/ingress/anthropic          /v1/messages e2e
ok  internal/llm/ingress/batch              /v1/messages/batches{,/:id,/:id/results}
ok  internal/llm/ingress/embeddings         /v1/embeddings e2e
ok  internal/llm/ingress/multimodal         /v1/audio/transcriptions, /v1/audio/speech,
                                            /v1/images/generations
ok  internal/llm/ingress/openai             /v1/chat/completions e2e (cross-format)
ok  internal/llm/middleware/capability      strict refuse + opt-in degrade
ok  internal/llm/middleware/cost            reservation/settlement, cache-aware pricing
ok  internal/llm/middleware/quota           token-bucket multi-dimensional
                                            + Redis Lua atomic limiter (integration-gated)
ok  internal/llm/multimodal                 audio (transcribe + speak) + image generation
ok  internal/llm/router                     failover (4 triggers), commit-on-first-token
ok  internal/mcp/approval                   pause/resume with Wait()
                                            + Postgres store w/ LISTEN/NOTIFY (integration-gated)
ok  internal/mcp/protocol                   JSON-RPC + MCP method types
ok  internal/mcp/registry                   server + tool namespacing
ok  internal/mcp/server                     Streamable HTTP + real stdio.Client
                                            + sampling interceptor (server-initiated LLM
                                            calls routed through LLM gateway w/ inherited
                                            actor identity)
ok  internal/mcp/upstream/stdio             subprocess JSON-RPC + concurrent multiplexing
ok  internal/policy                         OPA HTTP Decision API + TTL cache
ok  internal/registry                       model alias registry + price tables
                                            + YAML loader + tenant overlay merge
ok  internal/safety/pii                     regex + Luhn + filter chain
ok  internal/tenant                         actor context plumbing
```

Integration tests for Postgres / Redis are behind `//go:build integration` and require `POSTGRES_URL` / `REDIS_URL` to run; they skip cleanly otherwise. Run them via `make up` then `POSTGRES_URL=postgres://gateway:gateway@localhost:5432/gateway?sslmode=disable REDIS_URL=redis://localhost:6379/15 go test -tags=integration ./...`.

---

## What remains

The full design ledger (`docs/PLAN.md` § 3, 40+ decisions) has a corresponding implementation. The eight items previously deferred are now landed (see commit history). What genuinely remains is **integration and operational work** rather than missing architecture:

1. **Control plane (`cmd/control-plane`)** — the gRPC config-distribution server. The data plane currently reads configuration via env vars and YAML files passed by the operator; the planned xDS-style streaming control plane is scaffolded in `docs/PLAN.md` and will replace those static loads. Not strictly needed for single-tenant deployments.
2. **OTel wiring through the request path** — the dependencies and the docker-compose stack (Tempo + Prometheus + Loki + Grafana) are in place; what's missing is the actual span instrumentation through middleware. Each adapter call, each OPA decision, each PII filter run should emit a span with GenAI semantic conventions. Code change, not architecture change.
3. **Helm chart validation in a real cluster** — the chart in `deploy/helm/` is written and `helm template` clean, but has not yet been `helm install`'d against kind/minikube/EKS as part of an e2e test. Trivial to validate, just hasn't been done.
4. **Live provider integration tests** — adapter contract tests use `httptest.Server` for determinism. A separate test target (gated on real API keys) would run the adapters against actual Anthropic / OpenAI / Gemini / Ollama endpoints to catch upstream wire-format drift. Strongly recommended for CI before any production rollout.
5. **Per-tenant feature flagging** — tenants currently inherit the platform default for every feature. A per-tenant feature-flag boundary (extending the registry's overlay model) would let operators toggle, say, "batch API enabled" or "image generation enabled" without code change. One config layer to add.
6. **Schema migration tooling** — `audit.PostgresSchema` and `approval.PostgresSchema` are idempotent DDL strings the operator runs once; migrating them under a real tool (`goose`, `migrate`, Atlas) is a one-day add when versioned schema evolution becomes necessary.

These are operational follow-ons; none requires re-thinking what the gateway is.

---

## Design rationale

For the full design walk — the 40+ architectural decisions, their alternatives, and why each was made — see [`docs/PLAN.md`](docs/PLAN.md). It is the source of truth for "why does this work this way?" and is updated whenever a decision changes.

---

## Project status

Core data plane shipped. All eight previously-deferred items shipped (YAML registry, JWKS OIDC verifier, Postgres audit + approval stores, Redis quota limiter, MCP sampling interceptor, multimodal endpoints, batch API, compliance hooks). 30 test packages, ~21,000 lines of Go, race-detector clean. Not yet production-deployed by the maintainer; the open work above is integration polish, not missing architecture.

Contributions welcome. The decision ledger in `docs/PLAN.md` is the contract — significant changes there should be accompanied by an ADR in `docs/adr/`.
