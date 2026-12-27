// Feeds: where each of a problem's tasks stands, what each of its agents does
// and when somebody last wrote on its board, in one document per problem that
// screens listen to (issue #364). The desk and the checker write it after they
// move a task, the desk when an agent starts or stops something or somebody
// writes, and the checker as it gets on with a check. Whoever reads the problem
// reads it: it says only what the status feed says to all of them, so it never
// holds a hand-in or a verdict.

@id("feed-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Feed
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

@id("agent-read-feed")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Feed
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

@id("feed-service-write")
permit (
  principal is Workload,
  action in [Action::"create", Action::"update"],
  resource is Feed
)
when { principal.roles.contains("desk") || principal.roles.contains("checker") };

@id("feed-service-only")
forbid (
  principal,
  action in [Action::"create", Action::"update", Action::"delete"],
  resource is Feed
)
unless {
  principal is Workload && (principal.roles.contains("desk") || principal.roles.contains("checker"))
};

// A feed stays its problem's.
@id("feed-fields")
forbid (
  principal,
  action == Action::"update",
  resource is Feed
)
unless { context has updateMask && ["tasks", "agents", "notes", "checking", "checks", "branch"].containsAll(context.updateMask) };

// Anyone follows a public problem's feed, signed in or not.
@id("public-read-feed")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Feed
)
when { resource.problem has visibility && resource.problem.visibility == "public" };
