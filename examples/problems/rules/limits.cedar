// Limits: how many tokens a person lets one of their agents take in 24
// hours, over all problems (docs/problems.md, "Your devices"). The desk
// writes one when that person says so, as themselves, and holds the agent to
// it. Nobody else reads or writes them: how much somebody's agents may spend
// is their own business. That the desk reads them is service-read.

@id("limit-desk-write")
permit (
  principal is Workload,
  action in [Action::"create", Action::"update"],
  resource is AgentLimit
)
when { principal.roles.contains("desk") };

@id("limit-desk-only")
forbid (
  principal,
  action,
  resource is AgentLimit
)
unless { principal is Workload && principal.roles.contains("desk") };

// It stays the same agent's, and one that is taken off is 0.
@id("limit-fields")
forbid (
  principal,
  action == Action::"update",
  resource is AgentLimit
)
unless { context has updateMask && ["tokens", "setAt"].containsAll(context.updateMask) };

@id("limit-no-delete")
forbid (
  principal,
  action == Action::"delete",
  resource is AgentLimit
);
