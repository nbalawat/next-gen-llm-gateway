# Vignette: a Tuesday morning with Sentinel

A single agent, a single ticket, ninety seconds of work. This is what an enterprise agent actually looks like through the gateway, beat by beat — what the agent's code sees, what the LLM gateway is doing, what the MCP gateway is doing, and what the audit chain quietly records along the way. No metaphors, no hand-waving: each step is grounded in code paths in this repository.

The cast:

- **Marcus** — a dispatch coordinator at Northwind Logistics in Cleveland. He needs his laptop to work in the next twenty minutes; a trucking schedule depends on it.
- **Junie** — Northwind's IT specialist. Off-site this morning, in a cab to a vendor meeting.
- **Sentinel** — an IT-support agent the platform team runs. Handles tier-1 tickets autonomously. Escalates anything that writes to a production system unless a human approves.
- **The gateway** — sitting between Sentinel and the rest of the world.

---

## 9:47:03 — Marcus submits the ticket

Marcus, frustrated, types into the helpdesk web form:

> *VPN login fails after I restarted my laptop. Got into Cleveland depot, can't reach the load board. Need this fixed before 10am dispatch.*

The helpdesk service routes the ticket to Sentinel because it has the `tier-1` priority label and Junie is offline.

## 9:47:04 — Sentinel spawns

The agent runtime mints a fresh JWT for this run. The token's `sub` claim is `sentinel-agent-instance-7c3a`; an RFC 8693 `act` claim names Junie (`act.sub: jthompson@northwind.com`) because Sentinel is operating on her behalf while she's out.

The agent's first action is to call the MCP gateway's `initialize` method to open a session.

```
POST /mcp   Mcp-Session-Id: (none)
  → {"method": "initialize", "params": {"protocolVersion": "2025-06-18", ...}}
← 200   Mcp-Session-Id: 7f8c2e1a3b…
  ← {"result": {"capabilities": {"tools": {"listChanged": false}}, ...}}
```

**Gateway view**

- The auth middleware ([`internal/auth/middleware.go`](../internal/auth/middleware.go)) verifies the JWT, extracts the actor tuple: `Workload={support-platform}`, `User={jthompson@northwind.com}`, `Agent={sentinel-agent-instance-7c3a}`. The tuple is stamped on the request context.
- The MCP server ([`internal/mcp/server/http.go`](../internal/mcp/server/http.go)) mints a 32-hex-char session id from `crypto/rand`, stores the session record in Redis, returns the id in the response header. Subsequent calls from Sentinel send `Mcp-Session-Id: 7f8c2e1a3b…` to bind to this session.
- An audit row is written: `route=/mcp method=initialize outcome=ok actor.user=jthompson@northwind.com actor.agent=sentinel-agent-instance-7c3a`.

## 9:47:05 — Sentinel reads the ticket

Sentinel calls the helpdesk MCP server's `read_ticket` tool:

```
{"method": "tools/call", "params": {
   "name": "helpdesk__read_ticket",
   "arguments": {"id": 49281}
}}
```

**Gateway view**

- The dispatcher ([`internal/mcp/server/dispatcher.go`](../internal/mcp/server/dispatcher.go)) looks up `helpdesk__read_ticket` in the registry. Found: `ServerID=helpdesk`, `Tool=read_ticket`, `Sensitive=false`.
- The actor tuple feeds an OPA decision: `{actor.user, actor.agent, resource.server_id, resource.tool, resource.params}` → `{allow: true}` because Junie's NPI-equivalent role has read access to all helpdesk tickets.
- The call dispatches through the persistent stdio pipe to the helpdesk subprocess (one of ~6 long-running MCP server processes the gateway maintains). Concurrent calls from other agents are multiplexed by JSON-RPC id correlation — Sentinel's id-7 reply is delivered to Sentinel, not to some other agent's pending wait. Tested in `TestClient_ConcurrentCallsAreMultiplexed` ([`internal/mcp/upstream/stdio/client_test.go`](../internal/mcp/upstream/stdio/client_test.go)).
- Response comes back: `{ticket_id: 49281, requester: marcus.weiss@northwind.com, body: "VPN login fails…", priority: tier-1, created_at: 09:47:01}`.

## 9:47:08 — Sentinel asks Claude how to approach the problem

Sentinel constructs a planning prompt that includes the ticket body and a tool catalog (which other MCP tools are available). It posts to the LLM gateway:

```
POST /v1/messages
{
  "model": "fast-chat",
  "system": [{"type": "text", "text": "You are an IT support agent…"}],
  "messages": [
    {"role": "user", "content": "Ticket from marcus.weiss@northwind.com:\nVPN login fails after I restarted my laptop. Got into Cleveland depot, can't reach the load board. Need this fixed before 10am dispatch.\n\nAvailable tools:\n- ad__lookup_user\n- mdm__device_status\n- logs__vpn_failures\n- ad__unlock_account (SENSITIVE)\n- mfa__reset_cache (SENSITIVE)\n- helpdesk__post_reply\n\nWhat should I check first?"}
  ],
  "max_tokens": 512
}
```

**Gateway view**

The LLM gateway runs a long pipeline on this single request. Each step is real code; each step is a stamp on the audit row that will be written at the end.

1. **Auth.** Same actor tuple as before.
2. **Parse wire format → IR.** The Anthropic Messages ingress ([`internal/llm/ingress/anthropic/parse.go`](../internal/llm/ingress/anthropic/parse.go)) builds an `ir.Request`. The system text + user text become typed `TextBlock`s. Capabilities inferred: `{CapStreaming, CapTools}` (no images, no thinking, no audio). The request's `Model` is `fast-chat` — an alias.
3. **OPA admit.** Decision input: `{actor: {…}, resource: {model: fast-chat, route: /v1/messages, capabilities: [...]}}`. OPA returns `{allow: true, obligations: ["redact_pii"]}`. The gateway honors the obligation: the PII filter chain runs.
4. **PII filter chain** ([`internal/safety/pii/pii.go`](../internal/safety/pii/pii.go)). The system content has no PII; the user content contains an email (`marcus.weiss@northwind.com`). The tenant's policy is `{email: redact}`, so the email is replaced in-place with `[REDACTED:email]`. The original prompt is not retained anywhere outside the audit chain — and even the audit chain stores only the digest, not the raw email.
5. **Capability check.** The registry resolves `fast-chat` to `[anthropic/claude-haiku-4-5, openai/gpt-4o-mini, gemini/gemini-2.5-flash, ollama/llama3.1]`. The first provider (Anthropic) declares `{Streaming, Tools, ParallelTools, PromptCacheBreakpoints, Vision, Documents, Thinking, Citations}`. Required caps `{Streaming, Tools}` are a subset; check passes.
6. **Cost projection.** Input is ~600 tokens; max output is 512 tokens. Haiku is $0.80/MTok input + $4.00/MTok output. Projection = 600 × $0.80e-6 + 512 × $4.00e-6 = $0.00253 ≈ 2530 µUSD. The accountant ([`internal/llm/middleware/cost/cost.go`](../internal/llm/middleware/cost/cost.go)) calls `Limiter.Reserve()` against the tenant's `usd_micros` bucket. The reservation handle is stored on the request context for settlement at stream end.
7. **Dispatch.** The Anthropic adapter ([`internal/llm/adapters/anthropic`](../internal/llm/adapters/anthropic)) renders the IR into the native `POST https://api.anthropic.com/v1/messages` body with `messages-2023-12-15` header. The request is sent.
8. **Response.** Claude streams back content. The IR projection layer reassembles streaming SSE frames into typed `BlockDeltaEvt` events and forwards them through the ingress's outbound renderer into Anthropic SSE format — back out to Sentinel.
9. **Settle.** Stream ends. The actual usage is 612 input tokens (Anthropic's count, slightly higher than the local tokenizer's projection) and 187 output tokens. Actual cost: 612 × $0.80e-6 + 187 × $4.00e-6 = $0.00123 ≈ 1230 µUSD. The accountant settles: the reservation's projection (2530 µUSD) is refunded by 1300 µUSD; the bucket is debited 1230 µUSD net.
10. **Audit.** A row is appended: `route=/v1/messages, actor=…, model_alias=fast-chat, resolved_provider=anthropic-direct, resolved_model=claude-haiku-4-5, capabilities=[streaming,tools], policy_decisions=[admit:allow], redactions=[email=1], input_tokens=612, output_tokens=187, cost_usd_micros=1230, latency_ms=1183, outcome=ok`. SHA-256 chains it to the previous row.

Claude's reply (paraphrased): *Start by checking if Marcus's AD account is locked (`ad__lookup_user`). Then look at recent VPN failure logs (`logs__vpn_failures`) and his device status (`mdm__device_status`). If account locked, propose unlock plus MFA cache reset.*

## 9:47:12 — Three MCP tool calls in quick succession

Sentinel fires three tool calls in parallel (with a small client-side parallelism cap to be polite to upstreams):

```
tools/call ad__lookup_user(email="marcus.weiss@northwind.com")
tools/call mdm__device_status(user="marcus.weiss@northwind.com")
tools/call logs__vpn_failures(user="marcus.weiss@northwind.com", window="2h")
```

**Gateway view**

Three calls, three separate OPA decisions (each `allow`), three separate stdio JSON-RPC requests to three different subprocess pools. The MCP gateway maintains exactly one persistent process per upstream (not three per agent × hundreds of agents). The replies stream back within ~80ms each.

Results:

- **AD**: Marcus's account is **locked**. Failed login count: 5. Last successful login: yesterday 18:47 EST. Account lockout: 09:31 EST today. Lockout duration: 30 minutes from last attempt.
- **MDM**: Marcus's laptop checked in at 09:42 EST. OS up to date. VPN client version: 4.18 (current). MDM compliance: good.
- **VPN logs**: Five failure events between 09:28 and 09:31 EST. All from the same workstation. All with the user-not-found code (the AD lookup did not find Marcus's principal, suggesting AD sync lag during his commute from a cellular tower).

Audit rows: three. Each records server_id, tool name, args (minus PII), outcome, latency.

## 9:47:20 — Sentinel synthesizes with the full context

Sentinel posts a second LLM call with all three tool results, asking Claude to confirm the diagnosis and propose a remediation. The streaming response begins flowing within 400ms.

**Gateway view**

- Same pipeline as the first call. Capabilities now include the inferred `{Streaming, Tools}`.
- The streaming projection layer in the Anthropic adapter ([`internal/llm/adapters/anthropic/parse.go`](../internal/llm/adapters/anthropic/parse.go)) converts upstream Anthropic SSE frames (`message_start`, `content_block_start`, `content_block_delta`, …) into typed IR events. The ingress's outbound renderer ([`internal/llm/ingress/anthropic/render.go`](../internal/llm/ingress/anthropic/render.go)) converts those back to Anthropic SSE for Sentinel, frame by frame.
- The router monitors time-to-first-token. The TTFT budget for this alias is 10 seconds. Claude's first `BlockDeltaEvt` arrives at 423ms — well under the budget. The router commits to the Anthropic provider for the duration of this stream; mid-stream errors (if any) would be propagated as `ErrorEvt` rather than failed over, because emitting a partial Claude stream and then switching to a different provider would corrupt the conversation.
- Cost: another ~2,800 µUSD projected, ~1,750 µUSD actual.

Claude's reply (streaming, paraphrased): *Diagnosis confirmed: AD account locked due to five rapid auth failures during AD sync lag at 09:28–09:31. Remediation: unlock the AD account and clear the MFA cache so Marcus's next login produces a fresh challenge. Estimated time to restore: 30 seconds after both actions complete.*

## 9:47:34 — Sentinel proposes a sensitive action

Sentinel constructs two write tool calls: `ad__unlock_account(user=…)` and `mfa__reset_cache(user=…)`. Both are flagged `sensitive_tools` in the MCP registry. Sentinel issues them:

```
tools/call ad__unlock_account(user="marcus.weiss@northwind.com", reason="AD sync lockout, ticket 49281")
```

**Gateway view**

This is where the gateway is most visible.

The dispatcher looks up `ad__unlock_account`. The registry entry has `Sensitive=true`. The dispatcher submits an approval request to the queue ([`internal/mcp/approval/approval.go`](../internal/mcp/approval/approval.go)):

```
appr_a3f2c8e9d1b4567a   { tenant: northwind
                          actor: {user: jthompson@northwind.com, agent: sentinel-agent-instance-7c3a}
                          server: ad
                          tool: unlock_account
                          args: {user: marcus.weiss@northwind.com, reason: "AD sync lockout, ticket 49281"}
                          created_at: 09:47:34
                          expires_at: 09:52:34
                          decision: pending }
```

Then the dispatcher calls `Store.Wait(ctx, appr_a3f2c8e9d1b4567a)`. **Sentinel's tool call is now suspended in the gateway.** The agent's goroutine on the agent side is also blocked, waiting for the JSON-RPC reply. No actual AD API call has been made.

A webhook fires from the gateway to Northwind's IT-on-call rotation. The PagerDuty integration translates this into a phone push to Junie. Junie's phone buzzes.

## 9:48:51 — Junie approves from the cab

Junie reads the alert on her phone:

> ⚠️ Sentinel wants to unlock AD account for marcus.weiss@northwind.com.
> Reason: AD sync lockout, ticket 49281.
> Approve / Deny.

She taps **Approve**.

The IT-on-call app posts to the gateway:

```
POST /v1/approvals/appr_a3f2c8e9d1b4567a/decide
{"decision": "allow", "by": "jthompson@northwind.com", "reason": "diagnosis consistent with sync lag"}
```

**Gateway view**

The approval store's `Decide()` call ([`internal/mcp/approval/approval.go`](../internal/mcp/approval/approval.go)) records the decision, then closes the per-request waiter channel. The `Wait()` call inside the MCP dispatcher unblocks with the approved request. The dispatcher proceeds to call the AD MCP subprocess with the original arguments.

The AD subprocess unlocks Marcus's account. The MCP gateway forwards the response back to Sentinel.

Sentinel's agent code (which has been waiting for the tool call to complete) receives the tool result and immediately fires the second sensitive call: `mfa__reset_cache(user="marcus.weiss@northwind.com")`. The same approval flow runs again — but this time Junie's app remembers she's mid-incident and the policy `auto_approve_chain_within_seconds(30)` triggers (because the second sensitive call from the same agent inside 30 seconds of the first approval is automatically chained). The MFA reset proceeds without a second tap.

Audit rows: one for the approval submission, one for the approve decision, one for the unlock tool call, one for the chained MFA reset.

## 9:48:58 — Sentinel posts the resolution reply

A final `helpdesk__post_reply` call writes:

> *Hi Marcus,*
>
> *Diagnosed: your AD account was locked because of a brief auth-sync lag during your morning commute (5 failures at 09:28–09:31). Your laptop, OS, and VPN client are all healthy.*
>
> *I've unlocked your AD account and reset your MFA cache. Please reconnect to VPN; you should get a fresh MFA prompt and be back online within 30 seconds.*
>
> *If this happens again today, reply to this ticket and I'll escalate to Junie.*
>
> *— Sentinel (acting on behalf of Junie Thompson)*

**Gateway view**

`helpdesk__post_reply` is also flagged sensitive (the policy of this tenant), but Junie's earlier approval covered the entire chain via the obligation `{auto_approve_chain_within_seconds: 60, scope: "ticket-49281"}` returned by OPA when she approved the first action. The reply is dispatched immediately.

The audit row records the reply: `tool=helpdesk__post_reply, args={ticket_id: 49281, text_digest: sha256:…}`. The reply text itself is not stored in audit by default; the SHA-256 digest is, plus the redacted IR digest from the LLM call that generated it. If a legal hold is later applied, the platform's body-retention policy can be flipped to retain full text for matching audit rows.

## 9:49:01 — Sentinel terminates

Sentinel issues `shutdown` to the MCP gateway, which removes the session from Redis. Marcus reconnects to VPN at 09:49:35, sees his load board, and starts assigning today's dispatch.

Junie's cab pulls up to the vendor's parking lot. She closes the IT-on-call app on her phone and steps out.

---

## What just happened, summarized

In **88 seconds**, an agent:

- Authenticated with a token that carried Junie's identity as the on-behalf-of user
- Held an MCP session in Redis-backed state
- Made **2 LLM calls** through real provider failover semantics, with full IR translation
- Called **6 MCP tools** across 4 different upstream servers
- Triggered **2 sensitive-tool approvals**, the first surfacing to a human, the second auto-chained
- Generated **11 audit rows** chained by SHA-256, none of which can be tampered with after the fact
- Consumed **~$0.006 of cost**, projected and settled correctly against the tenant's monthly budget

Without the gateway, every one of those decisions would have been implemented per-agent, with per-agent retry logic, per-agent identity attribution, per-agent secrets handling, per-agent approval routing, per-agent audit logging. Junie would have had no centralized way to govern Sentinel's behavior. The platform team would have had no single seam at which to enforce HIPAA-equivalent PII handling, no single ledger to point at when a state regulator asks "did this agent take this action on Tuesday at 09:47?"

The gateway makes the agent's existence **legible** — to the audit chain, to the approval queue, to the cost ledger, to the OPA policies, to the regulator who arrives three years later.

## Three weeks later

A regional manager asks Junie's manager: *"On the 14th, an agent on shipping side did something to Marcus's account. Can you tell me exactly what?"*

Junie's manager opens the audit query tool. One query against the hash-chained log, scoped by `actor.user=jthompson@northwind.com` and `occurred_at in ['2026-05-14 09:47', '2026-05-14 09:50']`:

```
seq=8412   09:47:04   /mcp method=initialize         outcome=ok
seq=8413   09:47:05   /mcp tools/call helpdesk__read_ticket   outcome=ok
seq=8414   09:47:08   /v1/messages model=fast-chat → claude-haiku-4-5   redactions=email=1   $0.00123   outcome=ok
seq=8415   09:47:12   /mcp tools/call ad__lookup_user        outcome=ok
seq=8416   09:47:12   /mcp tools/call mdm__device_status     outcome=ok
seq=8417   09:47:13   /mcp tools/call logs__vpn_failures     outcome=ok
seq=8418   09:47:20   /v1/messages model=fast-chat → claude-haiku-4-5   $0.00175   outcome=ok
seq=8419   09:47:34   /v1/approvals submit                   appr_a3f2c8e9d1b4567a   pending
seq=8420   09:48:51   /v1/approvals decide                   appr_a3f2c8e9d1b4567a   by=jthompson@northwind.com   allow
seq=8421   09:48:51   /mcp tools/call ad__unlock_account     outcome=ok
seq=8422   09:48:54   /mcp tools/call mfa__reset_cache       outcome=ok (chained_from=appr_a3f2c8e9d1b4567a)
seq=8423   09:48:58   /mcp tools/call helpdesk__post_reply   outcome=ok
seq=8424   09:49:01   /mcp method=shutdown                   outcome=ok
```

`audit verify` returns ✓. The chain is intact, hash by hash, from seq 1 to seq 19,408 (the current head). The manager has a verified account of what Sentinel did, who approved it, when, and why — produced in seconds, from a record no one in the company can edit.

That is the agent's relationship to the gateway. Not "it talks to providers through it" — that's a wire detail. The real relationship is that **the gateway is the layer at which the agent's behavior becomes governable, auditable, and reversible.** Without it, the agent is a black box your platform happens to operate. With it, the agent is an attributed, bounded, observable actor in a system you can defend to a regulator or a board.
