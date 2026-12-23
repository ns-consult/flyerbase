// Locks: a person's yes to one exact spec version. The person must be one
// of the problem's lockers and must not be the spec's writer, who is also
// the person whose agent wrote it (see specs.cedar). The lock names the
// checker's card for that spec that its locker saw (cards.cedar): a spec
// is locked only after the spec check found nothing that blocks it, and a
// high-risk spec only after its locker opened each of its test files.

@id("lock-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Lock
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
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

// A lock names the card its locker saw: the checker's card for this very
// spec version, which found nothing that blocks a lock, by the hash the
// locker's screen showed. A card the checker wrote again later is a new
// card, so the lock says which one the yes was to.
@id("lock-needs-lockable-card")
forbid (
  principal,
  action == Action::"create",
  resource is Lock
)
unless {
  resource has card && resource has cardHash &&
  resource.card.spec == resource.spec && resource.card.specHash == resource.specHash &&
  resource.card.lockable && resource.cardHash == resource.card.hash
};

// A card that isn't low risk is locked only once its locker has opened
// each of its test files; low-risk cards can be confirmed together.
@id("lock-high-risk-opened")
forbid (
  principal,
  action == Action::"create",
  resource is Lock
)
when {
  resource has card && resource.card.risk != "low" &&
  !(resource has opened && resource.opened.containsAll(resource.card.testFiles))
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
