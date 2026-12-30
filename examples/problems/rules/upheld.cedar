// Upheld: a task's locked tests are right after all, although an attempt gave the task
// back as spec_seems_wrong (issue #337). That takes a task off the desk for everybody until
// new tests are locked, so a mistake costs a whole round of writing and attacking them. One
// answers one such attempt. The next one that finds the tests wrong takes the task off again.

@id("upheld-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is UpheldTests
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

@id("agent-read-upheld")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is UpheldTests
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

// An owner of the problem overrules the attempt, in their own name.
@id("upheld-create")
permit (
  principal is User,
  action == Action::"create",
  resource is UpheldTests
)
when {
  resource has by && resource.by == principal && !(resource has takenBack) &&
  (resource.problem.owner == principal || (resource.problem has owners && resource.problem.owners.contains(principal))) &&
  resource.release.problem == resource.problem &&
  resource.release.task == resource.task &&
  resource.release has specHash && resource.release.specHash == resource.specHash &&
  resource.release has why && resource.release.why == "spec_seems_wrong" &&
  resource.task.status == "open" &&
  resource.reason != ""
};

// Whoever called the tests wrong takes that back. It names nobody: the attempt says whose
// it was. An agent takes back only its own word, and what it does for a person needs that
// person's right as well.
@id("upheld-create-taken-back")
permit (
  principal is User,
  action == Action::"create",
  resource is UpheldTests
)
when {
  resource has takenBack && resource.takenBack && !(resource has by) &&
  resource.release.holder == principal &&
  resource.release.problem == resource.problem &&
  resource.release.task == resource.task &&
  resource.release has specHash && resource.release.specHash == resource.specHash &&
  resource.release has why && resource.release.why == "spec_seems_wrong" &&
  resource.task.status == "open" &&
  resource.reason != ""
};

@id("upheld-create-taken-back-agent")
permit (
  principal is Agent,
  action == Action::"create",
  resource is UpheldTests
)
when {
  principal.scopes.containsAny(["problems:handin", "desk"]) &&
  resource has takenBack && resource.takenBack && !(resource has by) &&
  resource.release has agent && resource.release.agent == principal &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal)) &&
  resource.release.problem == resource.problem &&
  resource.release.task == resource.task &&
  resource.release has specHash && resource.release.specHash == resource.specHash &&
  resource.release has why && resource.release.why == "spec_seems_wrong" &&
  resource.task.status == "open" &&
  resource.reason != ""
};

// No agent overrules another one, not even one that acts for the owner: they are of two
// minds about the tests, and only a person settles that.
@id("upheld-no-agents")
forbid (
  principal,
  action == Action::"create",
  resource is UpheldTests
)
unless { principal is User || (principal is Agent && resource has takenBack && resource.takenBack) };

@id("upheld-immutable")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is UpheldTests
);

// Anyone sees it on a public problem, as they see why the task was given back.
@id("public-read-upheld")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is UpheldTests
)
when { resource.problem has visibility && resource.problem.visibility == "public" };
