// Locks: a person's yes to one exact spec version. The person must be one
// of the problem's lockers and must not be the spec's writer, who is also
// the person whose agent wrote it (see specs.cedar).

@id("lock-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Lock
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal)
};

@id("lock-create")
permit (
  principal is User,
  action == Action::"create",
  resource is Lock
)
when {
  resource.by == principal &&
  resource.problem.lockers.contains(principal) &&
  resource.spec.problem == resource.problem &&
  resource.spec.task == resource.task &&
  resource.spec.hash == resource.specHash
};

@id("lock-not-own-spec")
forbid (
  principal,
  action == Action::"create",
  resource is Lock
)
when { resource.spec has writer && resource.spec.writer == principal };

// Locking is a person's act, never an agent's, not even one acting for a locker.
@id("lock-people-only")
forbid (
  principal,
  action == Action::"create",
  resource is Lock
)
unless { principal is User };

@id("agent-read-lock")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Lock
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

// A lock stays as the record of what was agreed.
@id("lock-immutable")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is Lock
);

// Anyone reads a public problem's locks: who agreed to which spec.
@id("public-read-lock")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Lock
)
when {
  resource.problem has visibility && resource.problem.visibility == "public"
};
