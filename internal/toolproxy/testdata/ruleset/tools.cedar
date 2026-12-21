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
