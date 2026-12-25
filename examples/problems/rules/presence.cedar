// Presence: where each of a problem's agents is, in one document per agent
// with what it last did at the desk and when it was last there (issue
// #661). The desk notes it, so an agent can't say so of itself or of
// another. Whoever reads the problem reads it.

@id("presence-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Presence
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

@id("agent-read-presence")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Presence
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

@id("presence-desk-write")
permit (
  principal is Workload,
  action in [Action::"create", Action::"update"],
  resource is Presence
)
when { principal.roles.contains("desk") };

@id("presence-desk-only")
forbid (
  principal,
  action in [Action::"create", Action::"update", Action::"delete"],
  resource is Presence
)
unless { principal is Workload && principal.roles.contains("desk") };

// It stays the same agent's on the same problem.
@id("presence-fields")
forbid (
  principal,
  action == Action::"update",
  resource is Presence
)
unless {
  context has updateMask &&
  ["model", "did", "task", "spec", "handin", "since", "until", "at", "seen"].containsAll(context.updateMask)
};

// Anyone sees who is at work on a public problem, as they see its leases.
@id("public-read-presence")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Presence
)
when { resource.problem has visibility && resource.problem.visibility == "public" };
