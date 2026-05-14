package gateway.mcp.dispatch

# mcp_sensitive_tools.rego — sample OPA policy for MCP tool dispatch.
#
# Inputs:
#   input.actor.{tenant, workload, user, agent}
#   input.resource.{server_id, tool, params}
#   input.action  ("invoke")

# Default: deny anything not explicitly allowed.
default decision := {
    "allow": false,
    "reasons": ["default_deny: no rule matched"],
}

# Allow reads from approved upstreams.
decision := {"allow": true, "obligations": ["audit_full"]} {
    input.resource.server_id in approved_read_servers
    input.resource.tool in approved_read_tools[input.resource.server_id]
}

approved_read_servers := {"crm", "billing", "support", "metrics"}

approved_read_tools := {
    "crm":     {"get_customer", "list_recent_tickets"},
    "billing": {"get_recent_invoices", "list_subscriptions"},
    "support": {"read_ticket", "list_categories"},
    "metrics": {"query_dashboard", "list_alerts"},
}

# Writes require approval — return allow with the require_approval
# obligation. The MCP dispatcher honors the obligation by routing
# through the approval workflow.
decision := {
    "allow": true,
    "obligations": ["require_approval", "audit_full"],
} {
    input.resource.tool in sensitive_writes[input.resource.server_id]
}

sensitive_writes := {
    "billing":    {"issue_refund", "credit_account", "modify_subscription"},
    "support":    {"post_reply", "close_ticket", "escalate_to_human"},
    "ad":         {"unlock_account", "reset_password"},
    "mfa":        {"reset_cache", "rotate_token"},
    "ehr":        {"draft_note", "post_note"},
    "lab":        {"order_test"},
    "pharmacy":   {"draft_prescription"},
    "github":     {"merge_pr", "create_pull_request"},
}

# Destructive operations require a stronger gate than ordinary writes:
# require_approval + multi_party (returned as an obligation the
# approval workflow recognizes as needing two distinct approvers).
decision := {
    "allow": true,
    "obligations": ["require_approval", "multi_party_approval", "audit_full"],
} {
    input.resource.tool in destructive_tools[input.resource.server_id]
}

destructive_tools := {
    "database": {"drop_table", "truncate_table", "delete_user"},
    "k8s":      {"delete_namespace", "force_delete_pod"},
    "github":   {"delete_repo", "force_push_main"},
}

# Parameter-level constraints: an action that would exceed a per-tenant
# limit is refused regardless of the actor's standing.
decision := {
    "allow": false,
    "reasons": ["amount_exceeds_tenant_limit"],
} {
    input.resource.tool == "issue_refund"
    input.resource.params.amount > tenant_refund_limit[input.actor.tenant]
}

tenant_refund_limit := {
    "acme":       1000.00,
    "globex":      500.00,
    "northwind":  5000.00,
}
