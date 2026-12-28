// What was said about ideas (issue #1092): people's words, and the items that agents would
// make of them. Nobody says anything about an idea before it is shown, so whoever reads the
// problem reads all of it.

@id("idea-say-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is IdeaSay
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

@id("agent-read-idea-say")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is IdeaSay
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

@id("idea-say-desk-create")
permit (
  principal is Workload,
  action == Action::"create",
  resource is IdeaSay
)
when { principal.roles.contains("desk") && resource.idea.problem == resource.problem };

@id("idea-say-desk-only")
forbid (
  principal,
  action == Action::"create",
  resource is IdeaSay
)
unless { principal is Workload && principal.roles.contains("desk") };

@id("idea-say-immutable")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is IdeaSay
);

@id("public-read-idea-say")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is IdeaSay
)
when { resource.problem has visibility && resource.problem.visibility == "public" };
