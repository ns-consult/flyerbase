// Notes: what people and agents write on a problem's board (issue #661), to
// everyone who works on it or to one of its agents, their questions and the
// answers. The desk writes each one for whoever says it, so it is the desk
// that says who may answer an agent. Whoever reads the problem reads them.

@id("note-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Note
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

@id("agent-read-note")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Note
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

@id("note-desk-write")
permit (
  principal is Workload,
  action in [Action::"create", Action::"update"],
  resource is Note
)
when { principal.roles.contains("desk") };

@id("note-desk-only")
forbid (
  principal,
  action in [Action::"create", Action::"update", Action::"delete"],
  resource is Note
)
unless { principal is Workload && principal.roles.contains("desk") };

// What somebody wrote stays as it is, and theirs. The desk only adds that a
// question was answered or closed, and that an agent got what was for it.
@id("note-fields")
forbid (
  principal,
  action == Action::"update",
  resource is Note
)
unless {
  context has updateMask &&
  ["open", "answeredAt", "closedBy", "readAt"].containsAll(context.updateMask)
};

// Anyone reads what is said on a public problem, as they read its summaries.
@id("public-read-note")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Note
)
when { resource.problem has visibility && resource.problem.visibility == "public" };
