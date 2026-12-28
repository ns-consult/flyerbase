// Locks: the yes to one exact spec version, after which its task goes to the
// agents. A person gives it, or the problem's own rules do.
//
// A person must be one of the problem's lockers and must not be the spec's
// writer, who is also the person whose agent wrote it (see specs.cedar). The
// lock names the checker's card for that spec that its locker saw
// (cards.cedar): a spec is locked only after the spec check found nothing
// that blocks it but fakes its locker accepts, and a high-risk spec, or one
// with such fakes, only after its locker opened each of its test files.
//
// The problem's owner may lock what their own agent wrote in one case: tests
// that it brought against a change (specs.cedar). Those only add to tests that
// were locked before, and what a task asks for is its owner's to say.
//
// Where the problem's owner sets lockAfterAttacks (issue #668), the desk
// locks a spec by itself and in nobody's name: once an attack finds nothing
// that gets past its tests, or after that many attacks, or once a second agent
// agrees with tests that another one brought against a change (issue #673).
// With closeGaps (issue #896), what gets past them in the last attack sends them
// back once more, and the desk locks the version that follows without another.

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
  resource has by && resource.by == principal && !(resource has attacks) && !(resource has opinion) &&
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
when { resource.spec has writer && resource.spec.writer == principal }
unless {
  principal is User && resource.spec has against &&
  (resource.problem.owner == principal || (resource.problem has owners && resource.problem.owners.contains(principal)))
};

// The desk's own lock counts how many versions of the task's tests have been
// attacked, this one included unless nobody attacks it any more.
@id("lock-by-rules")
permit (
  principal is Workload,
  action == Action::"create",
  resource is Lock
)
when {
  principal.roles.contains("desk") && resource.problem has lockAfterAttacks &&
  !(resource has by) && !(resource has opinion) && resource has attacks && resource.attacks > 0 &&
  resource.spec.problem == resource.problem &&
  resource.spec.task == resource.task &&
  resource.spec.hash == resource.specHash
};

// It also locks tests that an agent brought against a change, once another agent
// has agreed with them (opinions.cedar). They have had no attack of their own: they
// only add to tests that were locked before.
@id("lock-by-opinion")
permit (
  principal is Workload,
  action == Action::"create",
  resource is Lock
)
when {
  principal.roles.contains("desk") && resource.problem has lockAfterAttacks &&
  !(resource has by) && !(resource has attacks) &&
  resource has opinion && resource.opinion.agrees && resource.opinion.spec == resource.spec &&
  resource.spec has against &&
  resource.spec.problem == resource.problem &&
  resource.spec.task == resource.task &&
  resource.spec.hash == resource.specHash
};

// Until the problem's number of attacks, a fake that gets past the tests
// sends the spec back to its writer. Those that get past tests against a change
// got past the ones that these add to, which were locked all the same.
@id("lock-by-rules-after-attacks")
forbid (
  principal,
  action == Action::"create",
  resource is Lock
)
when {
  !(resource has by) && resource has card && !resource.card.lockable &&
  !(resource has attacks && resource.problem has lockAfterAttacks &&
    resource.attacks >= resource.problem.lockAfterAttacks)
}
unless { resource has opinion && resource.spec has against };

// Locking is a person's act, or the desk's on such a problem: never an
// agent's, not even one acting for a locker.
@id("lock-never-an-agent")
forbid (
  principal,
  action == Action::"create",
  resource is Lock
)
unless {
  principal is User ||
  (principal is Workload && principal.roles.contains("desk") && resource.problem has lockAfterAttacks)
};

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

// A lock names the card it goes by: the checker's card for this very spec
// version, by the hash the locker's screen showed. A card the checker wrote
// again later is a new card, so the lock says which one the yes was to. The
// card found nothing that blocks a lock, or only fakes that passed every
// gate: then the lock names the patch of each, and says why they are no
// reason to wait for a new version of the spec. A card that something else
// blocks has no acceptable fakes, so neither a person nor the rules lock on
// it.
@id("lock-needs-lockable-card")
forbid (
  principal,
  action == Action::"create",
  resource is Lock
)
unless {
  resource has card && resource has cardHash &&
  resource.card.spec == resource.spec && resource.card.specHash == resource.specHash &&
  resource.cardHash == resource.card.hash &&
  ((resource.card.lockable && !(resource has accepted)) ||
   (resource.card has acceptable && resource has accepted && resource has why &&
    resource.accepted == resource.card.acceptable && resource.why != ""))
};

// A person locks a card that isn't low risk, or that fakes got past, only
// once they have opened each of its test files; low-risk cards that nothing
// blocks can be confirmed together.
@id("lock-high-risk-opened")
forbid (
  principal,
  action == Action::"create",
  resource is Lock
)
when {
  resource has by && resource has card &&
  (resource.card.risk != "low" || !resource.card.lockable) &&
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
