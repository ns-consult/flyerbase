// Attacks: a lock assistant's attack on one spec version (issue #344): the
// fakes it wrote to game the spec's tests, the tests it flags, each with a
// one-line fix, and its rating of the risk. Only the desk writes them,
// after checking the assistant's model family, and nobody changes them, so
// the card the checker writes from one says what the assistant sent.

@id("attack-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Attack
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

@id("agent-read-attack")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Attack
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

// The attack must be on the spec it names, at that spec's hash.
@id("attack-desk-create")
permit (
  principal is Workload,
  action == Action::"create",
  resource is Attack
)
when {
  principal.roles.contains("desk") &&
  resource.spec.problem == resource.problem &&
  resource.spec.task == resource.task &&
  resource.spec.hash == resource.specHash
};

@id("attack-desk-only")
forbid (
  principal,
  action == Action::"create",
  resource is Attack
)
unless { principal is Workload && principal.roles.contains("desk") };

// Whoever drafted a spec, or acts for its writer, or planned its task as
// the lead, doesn't attack it: they would test their own work. The problem's
// owner decides on the tests anyway, so one of their agents may attack what
// another of them wrote, if it runs a model of another family.
@id("attack-not-the-drafter")
forbid (
  principal,
  action == Action::"create",
  resource is Attack
)
when { resource.spec has agent && resource.spec.agent == resource.assistant };

@id("attack-not-for-the-writer")
forbid (
  principal,
  action == Action::"create",
  resource is Attack
)
when {
  resource has person && resource.spec has writer && resource.spec.writer == resource.person &&
  !((resource.problem.owner == resource.person || (resource.problem has owners && resource.problem.owners.contains(resource.person))) && resource has family &&
    (if resource has writerFamily then resource.family != resource.writerFamily else !(resource has writerModel)))
};

@id("attack-not-the-lead")
forbid (
  principal,
  action == Action::"create",
  resource is Attack
)
when { resource.task has lead && resource.task.lead == resource.assistant };

@id("attack-immutable")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is Attack
);

// Anyone reads a public problem's attacks: how each spec was tried before
// it was locked.
@id("public-read-attack")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Attack
)
when {
  resource.problem has visibility && resource.problem.visibility == "public"
};
