// Splits: what somebody says about making an item in parts that is too big for one
// change, in those that whoever was to write its tests named when they gave it back
// (issue #674). The problem's owner and its lockers say it and, where the problem's
// rules lock its tests, an agent on a model of another family than whoever named them.
// With a yes, the desk adds the parts as tasks (tasks.cedar). Only the desk writes one,
// and nobody changes it.

@id("split-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Split
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

@id("agent-read-split")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Split
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

// It is about how somebody gave back a task of its own problem.
@id("split-desk-create")
permit (
  principal is Workload,
  action == Action::"create",
  resource is Split
)
when {
  principal.roles.contains("desk") &&
  resource.release.problem == resource.problem && resource.release.task == resource.task
};

@id("split-desk-only")
forbid (
  principal,
  action == Action::"create",
  resource is Split
)
unless { principal is Workload && principal.roles.contains("desk") };

// Somebody says it by themselves only if they decide on the problem's tests as well.
@id("split-by-whoever-decides")
forbid (
  principal,
  action == Action::"create",
  resource is Split
)
unless {
  resource has agent ||
  (resource has person &&
   ((resource.problem.owner == resource.person || (resource.problem has owners && resource.problem.owners.contains(resource.person))) ||
    resource.problem.lockers.contains(resource.person)))
};

// Agents say it only where they do without people to lock tests, too.
@id("split-agents-where-rules-lock")
forbid (
  principal,
  action == Action::"create",
  resource is Split
)
when { resource has agent && !(resource.problem has lockAfterAttacks) };

// Nobody says yes to parts that they named themselves, and neither does another agent of
// theirs: it would only be the same voice again. The problem's owner may split its tasks
// anyway, so they may, and so may another agent of theirs.
@id("split-not-ones-own")
forbid (
  principal,
  action == Action::"create",
  resource is Split
)
when { resource has agent && resource.release has agent && resource.release.agent == resource.agent };

@id("split-not-for-whoever-named-the-parts")
forbid (
  principal,
  action == Action::"create",
  resource is Split
)
when {
  resource has person && resource.release.holder == resource.person &&
  !(resource.problem.owner == resource.person || (resource.problem has owners && resource.problem.owners.contains(resource.person)))
};

// A model has the same blind spots as others of its family, so an agent that says it runs
// one of another, for certain.
@id("split-another-family")
forbid (
  principal,
  action == Action::"create",
  resource is Split
)
when { resource has agent }
unless {
  resource has family && resource.family != "" &&
  (!(resource.release has agent) ||
   (resource has writerFamily && resource.writerFamily != "" && resource.writerFamily != resource.family))
};

@id("split-immutable")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is Split
);

// Anyone reads why a public problem's items are made in parts, or aren't.
@id("public-read-split")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Split
)
when { resource.problem has visibility && resource.problem.visibility == "public" };
