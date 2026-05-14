# Scenarios: agents at scale

This document walks through five concrete production scenarios where the gateway is operating with hundreds of agents in flight. Each scenario describes the traffic shape, names the specific gateway features that come into play, and contrasts what would happen without the gateways. The point of these scenarios is to make the architectural value concrete: it is not the steady-state success path that justifies the gateway — it is the edge cases, the cost overruns, the rate-limit storms, the bad-tool calls, and the audit questions a year later.

Read these in any order. Together they cover the operational surface a real enterprise hits.

## Index

1. [Customer support swarm at peak](#1-customer-support-swarm-at-peak)
2. [CI/CD code-review fleet on a Monday-morning PR storm](#2-cicd-code-review-fleet-on-a-monday-morning-pr-storm)
3. [Overnight batch summarization across 500 agents](#3-overnight-batch-summarization-across-500-agents)
4. [Multi-tenant SaaS with hundreds of agents per tenant](#4-multi-tenant-saas-with-hundreds-of-agents-per-tenant)
5. [Regulated healthcare triage with attributed agent actions](#5-regulated-healthcare-triage-with-attributed-agent-actions)

---

## 1. Customer support swarm at peak

### Shape

It is Tuesday at 10:30 AM ET — peak inbound for a B2C support team. The customer-success platform spawns one **support agent** per inbound ticket and runs ~200 in parallel at peak. Each agent runs for ~3–5 minutes, performs the following loop:

```
read ticket
  → call LLM to classify intent + draft reply (streaming chat)
    → call CRM MCP tool: get_customer(id)        (read)
    → call billing MCP tool: get_recent_invoices (read)
    → if refund_needed:
        call billing MCP tool: issue_refund(amount, reason)  (write — sensitive)
    → call LLM to refine reply with new context (non-streaming)
    → call ticketing MCP tool: post_reply(ticket, text)      (write — sensitive)
```

Per-agent traffic: roughly 4 LLM calls (one ~2KB streaming, three small non-streaming) and 4–6 MCP tool calls. Across 200 agents: **~800 LLM calls and ~1,000 tool calls per 4-minute window** — sustained QPS of ~5 LLM / 5 tool. Anthropic Claude 3.5 Haiku is the primary model with OpenAI gpt-4o-mini as the secondary.

### What the LLM gateway is doing

**Identity attribution.** Each agent presents an OIDC service token. When the agent acts on behalf of a customer-service rep, the token includes an RFC 8693 `act` claim. The gateway's auth middleware ([`internal/auth/middleware.go`](../internal/auth/middleware.go)) builds the three-tuple actor — workload=support-platform, agent=agent-{uuid}, user=rep-{id} — and stamps it onto every downstream call's `context.Context`. Audit rows record all three; OPA policies see all three.

**Cost reservation per tenant.** The support platform is one tenant; its monthly Anthropic budget is $5,000 in micro-USD: `5_000_000_000` µUSD. Each LLM admit reserves projected cost (input tokens × $0.80/MTok + max output × $4.00/MTok for Haiku) against the tenant's USD bucket via `Accountant.Reserve()` ([`internal/llm/middleware/cost/cost.go`](../internal/llm/middleware/cost/cost.go)). At stream end, settlement refunds the difference between projection and reality. A buggy agent that runs away on token output is detected: settlement returns `ErrLimited` for the overrun, audit records the breach, and the agent's next call is blocked until refill.

**Failover on Anthropic rate limit.** At minute 7 of peak, Anthropic's `Tokens-Per-Minute-Input` ceiling kicks in and a few percent of calls start returning HTTP 429. The router ([`internal/llm/router/router.go`](../internal/llm/router/router.go)) classifies the `anthropic.APIError{StatusCode: 429}` via `adapters.HTTPStatusError`, marks it retryable, and falls over to OpenAI's `gpt-4o-mini` for those specific calls — **per-request, not per-deployment**. The 95% of calls that aren't bottlenecked continue going to Anthropic. No human intervenes; the audit log shows the resolved provider drift in real time.

**Commit on first BlockDelta.** When a streaming call to Anthropic stalls at 12 seconds without the first content delta (configurable TTFT budget, default 10s), the router cancels and tries OpenAI. The pre-stream events emitted by the Anthropic adapter are **buffered, not forwarded**, so the client never sees a partial Anthropic stream followed by a different OpenAI stream. The client experiences a slightly slower TTFT and a clean OpenAI completion. Tested in `TestRouter_Stream_TTFTTimeoutFailover`.

**PII redaction on the way in.** Customer ticket bodies contain emails, phone numbers, and occasionally credit card digits (when the user pasted their card on a refund request). The PII filter chain ([`internal/safety/pii/pii.go`](../internal/safety/pii/pii.go)) walks every `TextBlock` in the IR, redacts emails, phone numbers, and Luhn-verified card numbers with `[REDACTED:email]`, `[REDACTED:phone_us]`, `[REDACTED:credit_card]` markers before the request leaves the gateway. The agent's downstream provider never sees raw PII. Audit records the count of each category redacted.

### What the MCP gateway is doing

**Tool dispatch with namespacing.** Each tool the agent calls — `crm__get_customer`, `billing__get_recent_invoices`, `billing__issue_refund`, `ticketing__post_reply` — resolves through the registry ([`internal/mcp/registry/registry.go`](../internal/mcp/registry/registry.go)) to its upstream MCP server. The CRM server is an internal HTTP MCP endpoint; the billing and ticketing servers are subprocesses spawned at gateway startup. Concurrent calls from 200 agents are multiplexed over the persistent JSON-RPC pipes via id correlation (tested in `TestClient_ConcurrentCallsAreMultiplexed`).

**Approval for sensitive tools.** Both `billing__issue_refund` and `ticketing__post_reply` are flagged `sensitive_tools` in the registry. When an agent calls them, the dispatcher ([`internal/mcp/server/dispatcher.go`](../internal/mcp/server/dispatcher.go)) submits an approval request to the queue and blocks the agent's tool call via `approval.Store.Wait()`. The platform's approval policy (configured via OPA) routes refunds under $50 to **auto-approve** within 100ms based on the OPA obligation `{auto_approve_below_threshold: 50.00}`, and refunds over $50 to a human queue that surfaces in the support manager's dashboard. The agent loop pauses cleanly on those calls — no busy-wait, no timeout abuse.

**Subprocess pool stability.** With 200 agents firing tool calls, the subprocess MCP servers handle the load via the single persistent pipe. If a subprocess crashes, the gateway logs the stderr, kills the process, and respawns; in the meantime, in-flight calls to that server return an error that the agent's retry loop handles. No agent talks directly to subprocess stdin; all coordination is through the gateway, which means we never have 200 child processes per node.

### Without the gateways

- Each agent would call provider APIs directly with shared keys. When Anthropic 429s, each agent retries against the same key, amplifying the problem. **The platform's entire support flow stalls** for the duration of the rate-limit window. No per-call failover to OpenAI without per-agent custom integration code.
- Cost overruns are detected post-hoc when the monthly bill arrives. There is no tenant-scoped enforcement.
- PII flows verbatim to provider APIs. A customer who pasted their card number into a ticket sees the data leave the support platform's network.
- Refunds and reply posts execute without an approval boundary. A misclassified intent (agent thinks customer wants refund when they don't) issues the refund without any human gate.
- Audit rows are scattered across agent logs, provider dashboards, CRM logs, billing logs. Reconstructing what happened for a single customer ticket requires correlating six different systems.

---

## 2. CI/CD code-review fleet on a Monday-morning PR storm

### Shape

It is Monday at 9:15 AM in a 400-engineer organization. Sixty engineers push or open pull requests within a 20-minute window. The CI platform spawns one **code-review agent** per PR. Peak is **80 concurrent agents** running for ~4–10 minutes each. Each agent does:

```
checkout PR branch
  → call git MCP: list_changed_files, read_file(each)
  → call linter MCP: lint(file, lang)
  → call test-runner MCP: run_affected_tests
  → for each diff hunk:
      call LLM (Claude Opus): review hunk, propose comments
        → many small streaming calls
  → if approve_recommended and tests_pass:
      call github MCP: approve_pr      (write — sensitive)
      call github MCP: post_comments   (write — sensitive)
  → if approve_recommended and merge_ready:
      call github MCP: merge_pr        (write — destructive — sensitive)
```

Per-agent traffic: ~30 LLM calls (mostly streaming, 1–4KB), ~50 tool calls (mostly reads). Across 80 agents: **~2,400 LLM calls / 4,000 tool calls in 10 minutes** — sustained 4 LLM/s, 7 tool/s. Tier-1-reasoning alias targeting Claude Opus 4.7.

### What the LLM gateway is doing

**Logical alias resolution under load.** Every agent requests `model="tier-1-reasoning"`. The registry resolves this to an ordered preference list: `[anthropic/claude-opus-4-7, openai/o3, gemini/gemini-2.5-pro]`. At peak, Anthropic's per-org TPM hits its ceiling. The first ~75% of calls succeed against Anthropic; the rest fail over to OpenAI's o3 transparently, **per-call**. Within each agent's run, some hunks are reviewed by Opus and some by o3 — both produce valid reviews, the agent doesn't know or care.

**Capability negotiation prevents silent regressions.** Halfway through the storm, the platform team flips a feature flag to enable extended-thinking mode (`ext.anthropic.thinking={budget_tokens: 5000}`) for code reviews. Agents that request this set `Capabilities: {CapStreaming, CapTools, CapThinking}`. The OpenAI o3 fallback declares `CapThinking` in its capability matrix, so failover continues to work. If a future platform-team change accidentally points the failover at a non-thinking provider (say, an older OpenAI model), the capability middleware ([`internal/llm/middleware/capability/capability.go`](../internal/llm/middleware/capability/capability.go)) returns HTTP 422 — the agent surfaces a clear `capability_mismatch` error in CI logs, the engineer files a ticket against the wrong config, and **the regression is caught at change-time, not month-end**.

**Reservation/settlement bounds cost.** Each PR review reservation is `~50_000 input_tokens × $15/MTok + ~10_000 max_output × $75/MTok = $1.50` per agent. Eighty agents reserve **$120 worth of budget in 30 seconds**. The platform's CI tenant has a $500/hour ceiling. Tests in `TestAccountant_ReserveAndSettleRefund` ([`internal/llm/middleware/cost/cost_test.go`](../internal/llm/middleware/cost/cost_test.go)) verify the refund path; at scale, the result is that 80 agents reviewing PRs in parallel cannot accidentally spend the monthly budget in 10 minutes — the bucket runs dry, new admits return `429 + Retry-After`, and CI back-pressures cleanly.

**Audit log captures every review.** Each review produces an audit row recording (request_id, tenant=ci-platform, actor.agent=review-agent-{pr-number}, model_alias=tier-1-reasoning, resolved_provider=anthropic-direct OR openai-direct, capabilities={streaming, tools, thinking}, input_tokens, output_tokens, cost_usd_micros, latency_ms, outcome=ok). Three months later when an engineer asks "why did the review on PR 1234 take 9 minutes?", the audit chain ([`internal/audit/audit.go`](../internal/audit/audit.go)) answers in one query, with cryptographic guarantee that the row hasn't been edited.

### What the MCP gateway is doing

**Sensitive-tool approvals for merges.** `github__merge_pr` is flagged `sensitive_tools: true` in the registry. The platform's OPA policy distinguishes auto-merge eligibility:
- Trivial diffs in test files, with all checks green and an agent's `recommend=approve` → auto-approve in OPA decision with obligation `{require_approval: false}`.
- Diffs in production code paths, library upgrades, or anything touching `cmd/`, `deploy/` → OPA returns `{require_approval: true}`, the gateway suspends the call via `approval.Store.Wait()`, and a human approver decides.

`TestDispatcher_ApprovalDenyShortCircuits` ([`internal/mcp/server/dispatcher_approval_test.go`](../internal/mcp/server/dispatcher_approval_test.go)) proves the deny path doesn't invoke the upstream. In production: if an engineer denies a merge approval, the GitHub MCP tool is never called, no API request hits GitHub, no merge happens.

**Approval queue resilience.** The approval store backs a queue endpoint at `/v1/approvals?only_open=true` (production-backed by Postgres for durability). A subset of 80 agents are blocked on approval; their gateway-side state survives gateway restarts because pending approvals are durable. If the gateway pod is restarted at 9:20 AM during the storm, the 12 agents waiting for approval **resume from the same request id** when the gateway comes back up; no agent loses its pending refund or approval.

**Tool dispatch parallelism.** The 80 agents collectively issue ~4,000 tool calls in 10 minutes. The MCP gateway's subprocess pool maintains one persistent stdio connection per upstream server, and the `stdio.Client` multiplexes concurrent calls via JSON-RPC id correlation. The `TestClient_ConcurrentCallsAreMultiplexed` test verifies this under contention. The result: 80 agents share **3 subprocess processes** (one each for git, linter, test-runner, github) instead of spawning ~320 per-agent subprocesses. CI host CPU and memory stay flat.

### Without the gateways

- Each agent gets its own GitHub token, its own Anthropic key, manages its own retry logic. **Eighty different rate-limit retry implementations.** When Anthropic 429s, every agent independently re-tries against Anthropic — no per-call failover to OpenAI.
- Each agent spawns its own subprocess MCP servers — 80 git instances, 80 linter instances. Host memory spikes, the CI runners thrash.
- A misconfigured agent that calls `github__merge_pr` on a wrong commit goes through, since there is no gate. Reverting requires the engineer to roll back manually.
- An engineer asks "what reviewed my PR last Tuesday and why did it propose this comment?" Three weeks later, no one knows — agent logs were rotated, provider dashboards don't carry actor information, the question is unanswerable.

---

## 3. Overnight batch summarization across 500 agents

### Shape

Every night at 02:00, the platform spawns **500 agents** to summarize yesterday's worth of activity for a customer-success team. Each agent processes one customer account, reads the last 24 hours of:
- Their session screenshots (vision-required LLM input)
- Their support tickets
- Their billing events

Each agent runs for ~2–3 minutes and produces a one-paragraph human-readable summary stored back in the data lake. Per-agent traffic: 1 large vision LLM call (Anthropic Opus, ~5 images at 1024×768), 1 small text LLM call, 4 MCP tool reads (account, sessions, tickets, billing) and 1 MCP tool write (post summary to data lake). Across 500 agents: **1,000 LLM calls and 2,500 tool calls over 30 minutes** — sustained 0.5 LLM/s and 1.4 tool/s.

### What the LLM gateway is doing

**Strict capability enforcement on vision.** Every agent's request sets `Capabilities: {CapVision, CapStreaming}` because the request body contains `ImageBlock`s. The registry's `tier-1-vision` alias resolves to `[anthropic/claude-opus-4-7, openai/gpt-4o, gemini/gemini-2.5-pro]`. If the platform team accidentally reorders the registry to put a non-vision model first (say, `o1-mini`), the router skips it (the capability middleware refuses) and falls through to a vision-capable provider. The agent never sees a "tool failed" because someone misconfigured a registry — the gateway prevents the wrong-model dispatch at change-time. Tested in `TestRouter_InvokeFailsOverPastCapabilityGap`.

**Image-block IR preserves fidelity.** The IR's `ImageBlock` ([`internal/ir/content.go`](../internal/ir/content.go)) carries either a URL (Anthropic and OpenAI both support URL sources) or base64-encoded inline data with a MIME type. On Anthropic, both forms map to the native `image` content block. On OpenAI, both forms map to the `image_url` part — base64 is encoded as a `data:` URI on the way out (`imageURL()` helper in the OpenAI render). On Gemini, the base64 becomes `inlineData{mimeType, data}` and the URL becomes `fileData{mimeType, fileUri}`. **No image is silently dropped** across provider boundaries; if a destination provider doesn't support a given source type, the capability check fires upstream.

**Cost-aware scheduling at scale.** A vision request to Claude Opus is **~10× more expensive** than a text-only call. The reservation logic computes the projection accurately because the registry's `Price` for `anthropic/claude-opus-4-7` is set correctly. With 500 agents each reserving ~$0.15, the tenant's nightly budget of $100 is exactly enough — the 501st agent that day would get `429 Retry-After`, audit captures the cap, and the platform team has a clean signal for budget-vs-volume forecasting.

**Provider rotation under quota pressure.** Anthropic's per-org TPM ceiling is roughly 400K input tokens/minute on their default tier. With 500 vision agents each averaging 10K input tokens, the gateway is staying just under the cap. When a 3-minute spike pushes 80 agents to fire simultaneously, the bucket overflows and the next ~50 agents fail over to OpenAI's `gpt-4o`. Both providers process the queue in parallel. **All 500 jobs complete on time**, none stall waiting for Anthropic to refill.

### What the MCP gateway is doing

**Read-mostly traffic, no approvals needed.** None of the read tools (`crm__get_account`, `sessions__list`, `tickets__list`, `billing__list`) are flagged sensitive. They pass through the OPA admit decision and dispatch directly. The single write tool (`datalake__post_summary`) is sensitive only at first; once OPA confirms it's the trusted batch service-account writing to a service-account-owned bucket, the gateway can be configured to auto-approve without human intervention via an OPA obligation: `{auto_approve_if: actor.workload == "summarization-batch"}`.

**Subprocess lifecycle for nightly jobs.** The MCP gateway holds persistent subprocess connections; nightly jobs don't pay subprocess-spawn cost per agent. 500 agents share ~5 upstream subprocesses (crm, sessions, tickets, billing, datalake). Subprocess `stderr` is drained to a logger and shows up in the gateway's structured logs alongside the rest of the audit trail.

**Result writes are individually audited.** Each `datalake__post_summary` call writes one audit row (with the customer-account-id as a metadata field). When a customer complains a year later about a summary being inaccurate, the audit chain can be queried by account-id and answer "this summary was generated by agent X, using model `tier-1-vision` resolved to Anthropic Opus, on date Y, costing Z µUSD" — and the hash chain proves the row hasn't been edited since the night it was written.

### Without the gateways

- Each agent makes raw Anthropic API calls. If Anthropic's TPM is exhausted, **all 500 agents wait**. No graceful failover.
- A misconfigured agent that submits a non-vision request to a vision-required workflow returns a confusing 400 from Anthropic ("model doesn't support image input"). Engineers spend hours debugging.
- The nightly budget overshoots because tracking is post-hoc. The customer-success team's finance director sees the bill at month-end and asks who authorized it; the answer is "the batch ran longer than usual."
- Audit by account-id is impossible without instrumenting every agent independently.

---

## 4. Multi-tenant SaaS with hundreds of agents per tenant

### Shape

A B2B AI-agent platform hosts ~30 customer tenants. Each tenant runs 10–200 agents at any given time. Total active concurrency: ~2,500 agents across the platform. Each tenant configures its own provider preferences, brings its own keys (BYOK) for some models, uses the platform's shared keys for others, has its own monthly LLM budget and its own MCP tool catalog. Every tenant must be **completely isolated**: tenant A's request never resolves against tenant B's keys, never appears in tenant B's audit, never reads from tenant B's MCP servers.

### What the LLM gateway is doing

**Tenant-scoped everything.** The actor tuple's `Tenant ID` field travels with every request. Every quota bucket key includes the tenant id (`tenant:t-acme:input_tokens` vs `tenant:t-globex:input_tokens`). Every audit row tags `tenant`. Every OPA decision input includes `actor.tenant`. The `Quota.Key.String()` format ([`internal/llm/middleware/quota/quota.go`](../internal/llm/middleware/quota/quota.go)) is `<dim>:<unit>:<value>` — by design, tenants cannot collide.

**Per-tenant provider keys via Vault.** When a tenant configures BYOK, their Anthropic key is stored under `vault://kv/tenants/t-acme/anthropic` and loaded on-demand by the adapter (the gateway caches with short TTL and rotates on key change). Tenants that don't BYOK fall back to a shared pool with **separate quota counters** — so shared-pool tenants can't starve out paying tenants, and vice versa. The Anthropic adapter's `Config{APIKey: ...}` field is populated per-tenant per-request via the credential-loading middleware (this is the wiring layer one tier above the adapter itself).

**Per-tenant model registry overlays.** Tenant A's `tier-1` alias resolves to `[anthropic/claude-opus-4-7, openai/o3]`; tenant B's resolves to `[gemini/2.5-pro, anthropic/claude-opus-4-7]`. The registry interface supports per-tenant overlays — the tenant-specific resolution list is consulted before the platform default. Tenants that want to disable a provider for compliance reasons (e.g., a healthcare tenant that doesn't allow Gemini due to data-residency concerns) simply omit it from their list and the router won't dispatch to it.

**Strict isolation on PII redaction policy.** Each tenant declares its `Policy` for the PII filter chain. Tenant A redacts SSNs but allows emails; tenant B blocks all medical record numbers; tenant C allows everything (development environment). These policies are loaded per-request from tenant config and applied to the IR before dispatch. The audit row records both **what was found** and **what action was taken**, so compliance teams can answer "did we let any SSN out to a provider for tenant A last quarter?"

### What the MCP gateway is doing

**Tenant-scoped tool catalogs.** When tenant A's agent calls `tools/list`, it sees only the upstream MCP servers tenant A is authorized for — `acme_crm`, `acme_billing`, etc. Tenant B sees `globex_servicedesk`, `globex_inventory`, etc. The registry's per-tenant overlay (planned: `Registry` adds a `ListToolsForTenant(tenantID)` method; the simple v1 implementation registers tenant-prefixed server ids so the global catalog naturally filters by tenant-prefixed prefix) ensures tenants cannot discover or call each other's tools.

**Approval routing per tenant.** Tenant A's CFO is the approver for any tool call over $1,000; tenant B's CTO is. The approval queue is tenant-scoped (`Filter{Tenant: "acme"}` on `Store.List()`, [`internal/mcp/approval/approval.go`](../internal/mcp/approval/approval.go)). Tenant A's approvers never see tenant B's pending approvals; the dashboard front-end queries the gateway's tenant-scoped endpoint.

**Sensitive-tool gates are per-tenant configurable.** Tenant A flags `database__write_row` as sensitive; tenant B doesn't (their use case is internal data wrangling where writes are expected). Both configurations coexist in the same registry with no cross-tenant influence.

### Without the gateways

- Each agent platform writes its own per-tenant credential-rotation logic, per-tenant rate-limit accounting, per-tenant audit isolation. **The platform team becomes a security team** by accident.
- Cross-tenant data leakage becomes a real risk: shared provider keys + shared audit logs + manual per-tenant policy enforcement means any agent bug becomes a multi-tenant data exposure.
- BYOK tenants want their keys never to leave their environment. Without a gateway that owns the credential-loading boundary, each agent process either pre-loads the key (and exposes it in process memory) or fetches per-request (and pays the latency).
- Approval queues that mix tenants violate every B2B SLA assumption.

---

## 5. Regulated healthcare triage with attributed agent actions

### Shape

A regional health network deploys **triage agents** at intake desks across 60 clinics. Each agent acts on behalf of a clinician who is logged into a workstation. The agent reads patient intake forms, suggests differential diagnoses by querying medical knowledge bases (MCP tools), drafts orders for routine labs and imaging, and writes a clinical note. **Every single action must be attributable to the clinician**, must satisfy HIPAA Privacy Rule logging, and must respect strict PII-block policies. Peak concurrency: ~300 agents across the network. Every agent runs for ~5–15 minutes per patient.

### What the LLM gateway is doing

**Three-tuple identity attribution is non-negotiable.** Each agent's request carries a JWT issued via RFC 8693 token exchange. The `sub` claim is the agent id (`triage-agent-clinic-N-station-M`); the `act.sub` claim is the clinician's NPI (National Provider Identifier). The auth middleware ([`internal/auth/middleware.go`](../internal/auth/middleware.go)) populates `actor.Agent = {ID: agent-id}` and `actor.User = {ID: clinician-NPI, Email: clinician-email}`. **Every** audit row records both. When a state medical board asks "did clinician Y order this lab on patient X?", the answer comes from the audit chain in one query.

**PII strict-block under HIPAA mode.** The healthcare tenant's PII policy is configured `ActionBlock` for all health-related categories: medical record numbers, dates of birth, patient names, addresses. Any inbound request that contains these in a non-redacted form is **rejected with HTTP 422** before being dispatched to an external provider. The platform's intake software is responsible for pre-redacting before submission; if it misses one, the gateway catches it and surfaces a clear error. The audit row records the redaction findings (which fields, how many) without storing the raw values.

**Per-tenant model registry with FedRAMP-eligible models only.** The healthcare tenant's registry restricts dispatch to providers with appropriate compliance posture (e.g., Anthropic's HIPAA-eligible models accessed via Anthropic's HIPAA-compliant endpoint, or Azure OpenAI in a Business Associates Agreement-covered region). The registry's resolution list does not include consumer Gemini or vanilla openai.com. The router cannot route outside the configured list — even if an agent somehow guesses at a different provider name, the registry's `Resolve()` returns `ErrAliasNotFound` and the gateway responds with HTTP 404.

**Capability requirements enforce model class.** Some clinical tasks (image interpretation of a wound photo, ECG strip) require vision. The agent sets `Capabilities: {CapVision, CapStreaming}` and the gateway refuses to dispatch to a non-vision provider — even if a provider is otherwise enabled — preventing the silent-class-downgrade failure mode where an image becomes invisible to the model.

### What the MCP gateway is doing

**Every clinical write goes through approval.** The MCP tools `ehr__draft_note`, `lab__order_test`, `imaging__order_study`, `pharmacy__draft_prescription` are all sensitive. The agent suggests; the clinician's workstation approves via the gateway's `/v1/approvals/{id}/decide` endpoint. **No EHR write happens without explicit clinician sign-off**, even when the agent recommends it confidently. `TestDispatcher_ApprovalDenyShortCircuits` proves the deny path: the upstream EHR tool is never called when the clinician denies.

**Approval workflow integrates with workstation UI.** The approval queue endpoint exposes pending approvals filtered by `Filter{Tenant: health-net, OnlyOpen: true}`. The clinician's workstation polls (or subscribes via WebSocket in a later phase) and surfaces pending agent suggestions as one-click approve/deny prompts. The clinician approves an order → the gateway resumes the `approval.Store.Wait()` → the tool call proceeds to the EHR system.

**Auto-deny on shift change.** The healthcare tenant configures `ApprovalTimeout: 30 minutes`. An agent's pending sensitive-tool call that doesn't get a decision within 30 minutes (clinician left for the day, didn't see the prompt) auto-expires with `DecisionExpired`, the tool call returns a structured error, and the agent's recovery loop notifies on-call. No write happens by default; no write happens after-the-fact.

**Tamper-evident audit for legal hold.** Every agent action — every LLM call, every tool call, every approval decision, every redaction — produces an audit row in the hash-chained log. The chain is exported nightly to immutable object storage. When a malpractice claim arrives 18 months after the fact, the legal team can produce a cryptographically-verified record of every action the agent took, every clinician sign-off, every order issued, every order suggested-but-denied. Hash-chain verification ([`internal/audit/audit.go`](../internal/audit/audit.go)) detects any post-hoc modification — including by the system's own administrators.

### Without the gateways

- Each clinic deploys its own agent runtime, calling Anthropic / OpenAI / Gemini directly. **PII leaves the clinic perimeter** unless every clinic correctly pre-redacts.
- Identity attribution is at best "the agent service did it" — the link to the human clinician is in the agent's logs, but those logs are not tamper-evident.
- A misclassified clinical note that gets written to the EHR without approval is **a Joint Commission reportable event** — there is no central audit, no central approval gate, no central proof that approvals were obtained.
- Adding a new approved provider in a new compliance region requires a code change in every agent client. The gateway makes it a registry-config change deployed centrally.

---

## A note on what these scenarios share

Every scenario shows the same handful of gateway features earning their keep:

| Feature | Scenario manifestation |
|---|---|
| Three-tuple identity | Customer rep → agent → support platform; clinician → agent → triage station; CI bot → agent → repo |
| Logical-alias router with failover | TPM exhaustion drives Anthropic→OpenAI handoff; capability gaps skip wrong-model resolutions |
| Strict capability negotiation | Vision required for screenshots/scans; thinking required for code review; refuses silent downgrade |
| Reservation/settlement quotas | $-denominated budgets enforced pre-admit; refunded on underspend; rejected on overrun |
| PII filter chain | Redaction in support; strict-block in healthcare; per-tenant policy |
| Tamper-evident audit | Per-customer, per-PR, per-account, per-patient queries answered with cryptographic guarantee |
| MCP sensitive-tool approval | Refunds, merges, EHR writes — every write gated through human or programmatic approver |
| Subprocess multiplexing | Hundreds of agents share a handful of subprocess MCP servers |

The pattern is consistent: the same architectural decisions that show up in the design ledger ([`docs/PLAN.md`](PLAN.md)) and the README's "why enterprise-grade" list (`README.md`) are the ones that pay off at scale. They are not features added because they sounded nice in a security review — they are operationally load-bearing the moment more than a handful of agents are running concurrently.
