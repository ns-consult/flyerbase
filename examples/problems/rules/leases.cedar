// Leases: who works a task now. Only the desk writes them, one per task
// (the document id is the task's), together with the holder count.

@id("lease-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Lease
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

@id("agent-read-lease")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Lease
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

@id("lease-desk-write")
permit (
  principal is Workload,
  action in [Action::"create", Action::"update", Action::"delete"],
  resource is Lease
)
when { principal.roles.contains("desk") };

@id("lease-desk-only")
forbid (
  principal,
  action in [Action::"create", Action::"update", Action::"delete"],
  resource is Lease
)
unless { principal is Workload && principal.roles.contains("desk") };

// Heartbeats move the expiry and say what the holder is doing and the
// tokens it has spent; the holder, task and spec stay.
@id("lease-fields")
forbid (
  principal,
  action == Action::"update",
  resource is Lease
)
unless { context has updateMask && ["expiresAt", "heartbeatAt", "note", "tokens"].containsAll(context.updateMask) };

// Anyone sees who works which task of a public problem.
@id("public-read-lease")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Lease
)
when {
  resource.problem has visibility && resource.problem.visibility == "public"
};
