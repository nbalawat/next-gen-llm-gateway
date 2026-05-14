# Enterprise MCP Gateway + LLM Gateway — Master Plan

Status: design complete; v0 scaffold in progress.
Owner: nbalawat (naveen.balawat@gmail.com)
Last touched: see `git log -- docs/PLAN.md`.

---

## 1. Goal

Build an enterprise-grade, cloud-agnostic **MCP Gateway** and **LLM Gateway** that run on a laptop via `docker compose` and lift unchanged to any major cloud. Avoid the LiteLLM-class failure mode (lossy universal-request translation). Preserve provider-native fidelity. Enforce policy, audit, cost, quotas, and safety as first-class concerns.

Primary callers in scope: internal services, autonomous agents, end users (browser/desktop), and external B2B partners — each with its own auth mode.

Providers in scope for v1: Anthropic (direct), OpenAI (direct), Google Gemini (AI Studio), and open-source models via Ollama (OpenAI-compatible). Bedrock / Vertex / Azure OpenAI are v2.

---

## 2. Top-level architecture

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
              │  • Ingress: OAI+Anth │       │  • Ingress: Strm-HTTP│
              │  • IR + middleware   │       │  • Egress: stdio/HTTP│
              │  • Adapters: 4 prov  │       │    /SSE/WS(flag)     │
              │  • Batch subsystem   │       │  • Tools + Resources │
              │  • Files / Embed /   │       │  • Approval pause    │
              │    Audio / ImageGen  │       │  • Sampling → LLM-GW │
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
                                                │  (PII side)  │
                                                └──────────────┘
   ┌───────────────────────────────────────────────────────────┐
   │ OTel: Tempo (traces) + Prometheus (metrics) + Loki (logs) │
   │ + Grafana (dashboards). Local in compose; OTLP in cloud.  │
   └───────────────────────────────────────────────────────────┘
   ┌───────────────────────────────────────────────────────────┐
   │ Ollama (local OSS adapter, Llama Guard, embedding fallback)│
   └───────────────────────────────────────────────────────────┘
```

### LLM gateway — per-request lifecycle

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

### MCP gateway — per-invocation lifecycle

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
      [4d] Route to upstream (stdio subprocess pool / HTTP / SSE / WS-flag)
      [4e] If upstream initiates sampling → forward to LLM gateway with
           inherited actor tuple; return result to upstream
[5]  PII filter on tool output
[6]  Mark output trust-level (untrusted) in audit trail
[7]  Audit row + OTel + cost (if sampling occurred)
```

---

## 3. Decision ledger

Every decision in the design tree, recorded in one place. Anything not here is undecided.

| Area | Decision |
|---|---|
| **Product shape** | Two services + shared control plane |
| **Callers** | Internal services + agents + end users + B2B partners |
| **Deployment** | Centralized, horizontally scaled; local-first via docker-compose |
| **Language** | Go (data plane and control plane) |
| **IdP** | Keycloak (OIDC + OAuth2 client-credentials + RFC 8693 token exchange) |
| **Policy** | OPA (Rego) with OCI-distributed bundles |
| **LLM ingress** | OpenAI Chat Completions + Responses; Anthropic Messages (both native) |
| **LLM IR** | Typed content-block model with per-provider extension namespaces |
| **Capability policy** | Strict refuse by default; opt-in degrade per request/policy |
| **Providers v1** | Anthropic, OpenAI, Gemini (AI Studio), Ollama (OSS) |
| **State store** | Redis (hot) + Postgres (durable) |
| **Model addressing** | Logical aliases with provider preference list, Git-versioned registry |
| **Failover triggers** | Conn/DNS/TLS; 5xx/429; TTFT timeout; capability gap |
| **Streaming failover** | Commit on first token; propagate upstream error mid-stream |
| **Tenancy** | Logical (tenant_id everywhere) with physical hooks for v2 |
| **Identity propagation** | Three-tuple actor (workload, user, agent) via Keycloak token exchange |
| **Provider keys** | Per-tenant via Vault + shared fallback pool |
| **Quota algorithm** | Token-bucket in Redis via Lua scripts |
| **Quota dimensions** | Tenant × principal × model × route |
| **Quota units** | Requests, input TPM, output TPM, dollars/period |
| **Overage** | Per-tier config: hard / graduated / soft |
| **Cost accounting** | Reservation at admit, settlement at stream end, daily reconciliation |
| **Prompt cache** | Provider-side passthrough + exact-hash gateway cache; semantic opt-in |
| **PII** | Pluggable Presidio + custom; per-tenant redact/block/log |
| **Injection & moderation** | Heuristics + Llama Guard + tool-output trust levels |
| **Audit** | Hash-chained append-only Postgres + cold export NDJSON |
| **MCP ingress** | Streamable HTTP only |
| **MCP egress** | stdio + Streamable HTTP + SSE + WebSocket (feature-flag, non-spec) |
| **MCP registry** | Git-backed manifest + per-tenant overlays; no auto-discovery |
| **MCP approvals** | Pause-and-resume; Redis in-flight + Postgres durable |
| **MCP sessions** | Redis-backed; any replica serves any session |
| **MCP sampling** | Intercepted; routed through LLM gateway with inherited actor |
| **MCP primitives v1** | Tools + Resources (with subscribe); prompts/roots deferred |
| **Dry-run** | Dual-registration `dry_run_target_server` in registry |
| **Observability** | OTel SDK → Tempo/Prom/Loki/Grafana local; OTLP any-backend cloud |
| **Config delivery** | xDS-style gRPC streaming with version ACK/NACK |
| **Local dev** | docker-compose + Tilt + Helm chart for cloud parity |
| **Tests v1** | Unit, adapter-contract fixtures, fake provider, conformance + fuzz |
| **Compliance** | SOC 2 + HIPAA-ready + FedRAMP design hooks |
| **Async/Batch** | First-class batch service (queue, polling, reconciliation) |
| **v1 endpoints** | Chat, Messages, Embeddings, File uploads, Audio, Image gen |
| **Supply chain** | goreleaser + cosign + syft SBOM + Trivy + Renovate, SLSA-3 target |

---

## 4. Phased delivery

| Phase | Scope | Weeks |
|---|---|---|
| **0 — Foundations** | Repo, build, docker-compose skeleton, control-plane proto, IR, OTel harness | 2–3 |
| **1 — LLM core** | Both ingress surfaces; 4 adapters; capability + routing + failover; quotas + cost; basic Grafana | 4–6 |
| **2 — Trust layer** | Presidio + injection heuristics + Llama Guard; hash-chained audit; full Keycloak token exchange | 3–4 |
| **3 — MCP gateway** | Streamable HTTP ingress; stdio/HTTP/SSE upstreams; registry; sessions; sampling; approvals; tools + resources | 4–6 |
| **4 — Bulk + multimodal** | Batch service; file uploads (MinIO); embeddings; audio; image generation | 4–5 |
| **5 — Hardening** | Helm parity; SOC 2 / HIPAA evidence; perf tuning; FedRAMP hooks; cloud playbooks | 3–4 |

Total: **20–28 weeks** with a 3–5 senior-engineer team.

---

## 5. Scope risks (flagged for owner review)

1. **Audio + image generation in v1.** Different wire formats, different latency. Likely a v1.1 split unless a confirmed consumer requires day-one.
2. **First-class batch in v1.** A separate subsystem with its own ops surface. Justified only if evals/bulk-classification workloads are queued.
3. **FedRAMP hooks vs FedRAMP authorization.** Plan calls for design hooks only (FIPS build option, US-region pin, no third-country deps). Actual FedRAMP Moderate authorization is year-plus and not in scope.

These are not blockers; they are explicit checkpoints to revisit before Phase 4 starts.

---

## 6. Repo layout

```
agent-mcp-llm-gateway/
├── cmd/
│   ├── control-plane/        # gRPC config server
│   ├── llm-gateway/          # LLM gateway data plane
│   ├── mcp-gateway/          # MCP gateway data plane
│   └── gateway-cli/          # admin CLI (later)
├── internal/
│   ├── ir/                   # canonical content-block IR + events
│   ├── auth/                 # OIDC / mTLS / token-exchange
│   ├── policy/               # OPA SDK wrappers + decision logger
│   ├── observability/        # OTel SDK init + GenAI semconv
│   ├── registry/             # model + MCP registries (Git-backed)
│   ├── tenant/               # tenant + actor types
│   ├── fakeprovider/         # deterministic test provider
│   ├── llm/
│   │   ├── ingress/          # OpenAI and Anthropic HTTP handlers
│   │   ├── adapters/         # anthropic, openai, gemini, ollama
│   │   ├── middleware/       # capability, quota, cost, redact, audit
│   │   ├── router/           # alias resolution, failover, streaming commit
│   │   └── batch/            # async batch subsystem
│   └── mcp/
│       ├── ingress/          # Streamable HTTP handler
│       ├── egress/           # stdio / HTTP / SSE / WS upstream clients
│       ├── registry/         # MCP-specific registry view
│       ├── session/          # Redis-backed session store
│       └── approval/         # pause-and-resume workflow
├── proto/                    # gRPC schemas (control plane, internal)
├── deploy/
│   ├── compose/              # docker-compose.yaml + provisioning
│   └── helm/                 # Helm chart for k8s
├── test/
│   ├── contract/             # recorded provider fixtures
│   ├── conformance/          # capability matrix tests
│   └── e2e/                  # whole-system e2e
├── docs/
│   ├── PLAN.md               # this file
│   └── adr/                  # architecture decision records
├── scripts/
├── Makefile
├── go.mod
└── go.work
```

---

## 7. Build status (this session)

What this session delivers:

- ✅ **docs/PLAN.md** — this file. Durable across resets.
- ✅ **Monorepo scaffold** — directory structure, `go.mod`, `Makefile`, `.gitignore`.
- ✅ **IR core** — typed content-block model, provider extensions, streaming events.
- ✅ **Fake provider** — deterministic provider for tests.
- ✅ **Anthropic adapter** — first real adapter end-to-end through IR.
- ✅ **Anthropic Messages ingress** — HTTP `/v1/messages` parsing + SSE egress.
- ✅ **Capability middleware** — strict-refuse with opt-in degrade.
- ✅ **docker-compose stack** — full local dev stack.
- ✅ **Tests** — unit, contract, e2e green.

What remains (Phases 1.b–5):

- OpenAI Chat/Responses adapter + ingress.
- Gemini adapter.
- Ollama adapter.
- Model registry + alias router + failover.
- Real Keycloak + OPA integration (currently stubbed).
- Quotas + cost reservation/settlement.
- PII chain + injection heuristics + Llama Guard.
- Hash-chained audit log.
- MCP gateway (all phases).
- Batch subsystem; multimodal endpoints.
- Hardening (supply chain, compliance, perf).

---

## 8. How to use this document

- **Before starting any phase:** re-read sections 3 and 4. If a decision needs to change, update the ledger row and add an ADR under `docs/adr/` explaining why.
- **When onboarding a contributor:** the ledger is the canonical answer to "why did we do it this way?"
- **When a customer audit asks for design rationale:** sections 2, 3, 5 plus ADRs.

Decisions are durable. Code is replaceable. This document is the contract.
