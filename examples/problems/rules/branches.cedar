// Branches: what the branch holds that a problem's hand-ins collect on before a
// release, in one document per problem (issue #669). The checker reads it from
// the repository and writes it down here, so that the desk, which has no access
// to the repository, can say what the next release would bring. There is no such
// document before the branch exists, nor once it is gone.

@id("branch-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Branch
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

@id("agent-read-branch")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Branch
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

@id("branch-checker-write")
permit (
  principal is Workload,
  action in [Action::"create", Action::"update", Action::"delete"],
  resource is Branch
)
when { principal.roles.contains("checker") };

@id("branch-checker-only")
forbid (
  principal,
  action in [Action::"create", Action::"update", Action::"delete"],
  resource is Branch
)
unless { principal is Workload && principal.roles.contains("checker") };

// It stays its problem's.
@id("branch-fields")
forbid (
  principal,
  action == Action::"update",
  resource is Branch
)
unless { context has updateMask && ["branch", "commit", "into", "changes", "releases", "at"].containsAll(context.updateMask) };

// Anyone reads a public problem's: it names only hand-ins that passed.
@id("public-read-branch")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Branch
)
when { resource.problem has visibility && resource.problem.visibility == "public" };
