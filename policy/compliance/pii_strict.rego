package gateway.llm.admit

# pii_strict.rego — sample OPA policy for tenants that require
# strict PII handling (HIPAA, regulated finance). Decisions for
# /v1/messages and /v1/chat/completions ingress flow through here.
#
# Inputs (from internal/policy.Input):
#   input.actor.{tenant, workload, user, agent}
#   input.resource.{route, model, capabilities[]}
#   input.action  (always "invoke" for LLM admit)
#
# Returns one of:
#   {"allow": true, "obligations": [...]}     - admit with post-conditions
#   {"allow": false, "reasons": [...]}        - refuse

# Tenants that require strict PII redaction.
strict_pii_tenants := {"acme-healthcare", "northwind-finance"}

# Default: allow with PII redaction obligation. Audit captures findings
# regardless of action.
default decision := {
    "allow": true,
    "obligations": ["redact_pii", "audit_full"],
}

# Refuse if the tenant is in the strict set and the request requires
# the gateway to forward raw content to a provider that has not been
# attested for that tenant's compliance posture.
decision := {
    "allow": false,
    "reasons": ["pii_block: tenant requires medical_record_number block; request contains raw PHI"],
} {
    input.actor.tenant in strict_pii_tenants
    contains_unredacted_phi
}

contains_unredacted_phi {
    # The gateway's PII filter is responsible for redaction; this is a
    # belt-and-suspenders check that the ingress did NOT bypass the filter.
    # In practice the policy author wires this against an obligation flag
    # in input.context that signals whether the chain ran.
    not input.context.pii_filter_ran
}

# Capability-based denial: don't let strict-tenant calls land on a model
# that doesn't have an attested BAA / compliance posture for them.
decision := {
    "allow": false,
    "reasons": ["compliance: provider not attested for tenant"],
} {
    input.actor.tenant in strict_pii_tenants
    not attested(input.actor.tenant, input.resource.model)
}

# Per-tenant attestation map. Operators populate via data document.
attested(tenant, model) {
    # Example: acme-healthcare may use claude-opus-4-7 (BAA in place)
    # but not the consumer-tier Gemini.
    data.attestations[tenant][model]
}
