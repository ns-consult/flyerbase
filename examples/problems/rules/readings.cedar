// Readings: what an agent found when it read a change that had passed its
// tests (issue #673). It runs a model of another family than whoever made the
// change, and what it says stands beside the change for the person who decides
// about a release. Only the desk writes one, once it has checked who made the
// change, and nobody changes it.

@id("reading-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Reading
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

@id("agent-read-reading")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Reading
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

// It is about the hand-in that it names, which passed on the spec that it
// names.
@id("reading-desk-create")
permit (
  principal is Workload,
  action == Action::"create",
  resource is Reading
)
when {
  principal.roles.contains("desk") &&
  resource.handin.problem == resource.problem &&
  resource.handin.task == resource.task &&
  resource.handin.specHash == resource.specHash &&
  resource.handin has verified && resource.handin.verified
};

@id("reading-desk-only")
forbid (
  principal,
  action == Action::"create",
  resource is Reading
)
unless { principal is Workload && principal.roles.contains("desk") };

// Tests that it brings along show what it objects to, so there has to be
// something.
@id("reading-tests-need-an-objection")
forbid (
  principal,
  action == Action::"create",
  resource is Reading
)
when { resource has spec && !(resource has objects && resource.objects) };

// Whoever made a change doesn't read it, and neither does another agent of
// theirs: they would look at their own work. The problem's owner decides about
// the release anyway, so an agent of theirs may read what another of them made.
// So may any on a problem without locked tests, whose people all decide.
@id("reading-not-the-maker")
forbid (
  principal,
  action == Action::"create",
  resource is Reading
)
when { resource.handin has agent && resource.handin.agent == resource.agent };

@id("reading-not-for-the-maker")
forbid (
  principal,
  action == Action::"create",
  resource is Reading
)
when {
  resource has person && resource.handin has author && resource.handin.author == resource.person &&
  !(resource.problem.owner == resource.person || (resource.problem has owners && resource.problem.owners.contains(resource.person)) ||
    (resource.problem has untested && resource.problem.untested))
};

// A model has the same blind spots as others of its family, so the reader's is
// of another one, for certain. On a problem without locked tests any other agent may
// look: a small team may have tools of one maker only, or ones that don't say what they run.
@id("reading-another-family")
forbid (
  principal,
  action == Action::"create",
  resource is Reading
)
when {
  resource has makerModel && !(resource has makerFamily && resource.makerFamily != resource.family) &&
  !(resource.problem has untested && resource.problem.untested)
};

@id("reading-immutable")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is Reading
);

// Anyone reads what was found about a public problem's changes, as they see
// which ones passed.
@id("public-read-reading")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Reading
)
when { resource.problem has visibility && resource.problem.visibility == "public" };
