// Opinions: what a second agent says of the tests that another one brought with
// its objection to a change, and that the change fails (issue #673). It runs a
// model of another family than the agent that brought them. If it agrees that the
// task asks for what they check, the problem's rules lock them and turn the change
// down (locks.cedar, rejections.cedar). Only the desk writes one, once it has
// checked who brought the tests, and nobody changes it.

@id("opinion-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Opinion
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

@id("agent-read-opinion")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Opinion
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

// It is about a version of the task's tests that was written against the hand-in
// that it names, where the problem's rules lock tests. Such a hand-in is of the
// version's own problem and task (specs.cedar).
@id("opinion-desk-create")
permit (
  principal is Workload,
  action == Action::"create",
  resource is Opinion
)
when {
  principal.roles.contains("desk") && resource.problem has lockAfterAttacks &&
  resource.spec has against && resource.spec.against == resource.handin &&
  resource.spec.problem == resource.problem && resource.spec.task == resource.task
};

@id("opinion-desk-only")
forbid (
  principal,
  action == Action::"create",
  resource is Opinion
)
unless { principal is Workload && principal.roles.contains("desk") };

// Nobody gives one on tests that they brought themselves, and neither does another
// agent of theirs: it would only be the same voice again. The problem's owner may
// lock such tests anyway, so an agent of theirs may say what it thinks of what
// another one of them brought.
@id("opinion-not-on-ones-own")
forbid (
  principal,
  action == Action::"create",
  resource is Opinion
)
when { resource.spec has agent && resource.spec.agent == resource.agent };

@id("opinion-not-for-whoever-brought-it")
forbid (
  principal,
  action == Action::"create",
  resource is Opinion
)
when {
  resource has person && resource.spec has writer && resource.spec.writer == resource.person &&
  !(resource.problem.owner == resource.person || (resource.problem has owners && resource.problem.owners.contains(resource.person)))
};

// A model has the same blind spots as others of its family, so a second opinion
// comes from another one, for certain.
@id("opinion-another-family")
forbid (
  principal,
  action == Action::"create",
  resource is Opinion
)
unless {
  resource has family && resource has readerFamily &&
  resource.family != "" && resource.readerFamily != "" && resource.family != resource.readerFamily
};

@id("opinion-immutable")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is Opinion
);

// Anyone reads the opinions on a public problem, as they read the objections.
@id("public-read-opinion")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Opinion
)
when { resource.problem has visibility && resource.problem.visibility == "public" };
