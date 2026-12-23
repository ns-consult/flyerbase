// Cards: the checker's lock card for one spec version (issue #344): what
// the spec check found, the fakes it ran and the risk. Only the checker
// writes them and nobody changes them, so a person locking a spec can
// trust what the card says, and the lock can name the card they saw.

@id("card-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Card
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

@id("agent-read-card")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Card
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

// The card must be for the spec it names, at that spec's hash.
@id("card-checker-create")
permit (
  principal is Workload,
  action == Action::"create",
  resource is Card
)
when {
  principal.roles.contains("checker") &&
  resource.spec.problem == resource.problem &&
  resource.spec.task == resource.task &&
  resource.spec.hash == resource.specHash
};

@id("card-checker-only")
forbid (
  principal,
  action == Action::"create",
  resource is Card
)
unless { principal is Workload && principal.roles.contains("checker") };

@id("card-immutable")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is Card
);

// Anyone reads a public problem's cards: what was checked before each lock.
@id("public-read-card")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Card
)
when {
  resource.problem has visibility && resource.problem.visibility == "public"
};
