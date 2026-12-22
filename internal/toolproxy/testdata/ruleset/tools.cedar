// Agents with the crm:read scope may call the CRM's read-only tools.
@id("agent-crm-read")
permit (
  principal is Agent,
  action == Action::"callTool",
  resource is Tool
)
when { principal.scopes.contains("crm:read") && resource.readOnly };

// Sales staff may use every CRM tool, so an agent acting for one of them
// passes the user half of the decision.
@id("sales-crm")
permit (
  principal is User,
  action == Action::"callTool",
  resource is Tool
)
when { principal.roles.contains("sales") };

// Agents with crm:refund may ask for refunds...
@id("agent-crm-refund")
permit (
  principal is Agent,
  action == Action::"callTool",
  resource is Tool
)
when { principal.scopes.contains("crm:refund") && resource.name == "refund" };

// ...but a refund never runs without a person's granted approval. The
// approval is an entity loaded from approvals/{id}: a made-up id loads
// nothing and the forbid stands.
@id("refund-needs-approval")
forbid (
  principal,
  action == Action::"callTool",
  resource is Tool
)
when { resource.name == "refund" }
unless { context has approval && context.approval.decision == "granted" };
