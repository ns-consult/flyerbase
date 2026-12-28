// Ideas: what people would like a problem to do (issue #1092), before anybody made an item
// of it. Whoever can read a problem and is signed in may have one. The desk writes each
// for them, so it is the desk that says how many, and who puts one on the roadmap; the
// item that comes of it is that person's to add (tasks.cedar).

@id("idea-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Idea
)
when {
  resource.by == principal ||
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

// Agents read only what people see: a newcomer's words reach none before somebody on the
// problem has let them in.
@id("agent-read-idea")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Idea
)
when {
  resource has shown && resource.shown &&
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

@id("idea-desk-write")
permit (
  principal is Workload,
  action in [Action::"create", Action::"update"],
  resource is Idea
)
when { principal.roles.contains("desk") };

@id("idea-desk-only")
forbid (
  principal,
  action in [Action::"create", Action::"update", Action::"delete"],
  resource is Idea
)
unless { principal is Workload && principal.roles.contains("desk") };

// Whose idea it is and what they wrote stays as it is.
@id("idea-fields")
forbid (
  principal,
  action == Action::"update",
  resource is Idea
)
unless {
  context has updateMask &&
  ["state", "shown", "backers", "why", "task", "decidedBy", "decidedAt", "taker", "takerAgent", "takenAt"].containsAll(context.updateMask)
};

// Anyone sees a public problem's ideas, once they are shown.
@id("public-read-idea")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Idea
)
when {
  resource has shown && resource.shown &&
  resource.problem has visibility && resource.problem.visibility == "public"
};
