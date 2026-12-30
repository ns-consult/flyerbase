// Rejections: a no to a hand-in that passed (issue #344). The checker can
// only say that a hand-in passes its task's tests. Whoever reviews the pull
// request may find that it suits the tests and doesn't do what the task
// asks for. This is where they say so, and why, and the desk hands the task
// out again. When its work merged and was reverted, the checker does, and
// also when it can't merge any more (issue #646), or breaks something on the
// branch that the problem's work collects on (issue #669). Where the problem's own
// rules lock tests, two agents can do it with a test that it fails (issue #673).

@id("rejection-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Rejection
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

@id("agent-read-rejection")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Rejection
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

// The problem's owners and its lockers turn a hand-in down, in their own
// name. It passed the checker, and its task isn't done yet: work that has
// merged is taken back by reverting it. Where the problem's work collects on a
// branch of its own, they can until a release took it from there.
@id("rejection-create")
permit (
  principal is User,
  action == Action::"create",
  resource is Rejection
)
when {
  resource has by && resource.by == principal && !(resource has commit) &&
  !(resource has conflictsWith) && !(resource has broke) && !(resource has opinion) && !(resource has takenBack) &&
  (resource.problem.owner == principal || (resource.problem has owners && resource.problem.owners.contains(principal)) ||
   resource.problem.lockers.contains(principal)) &&
  resource.handin.problem == resource.problem &&
  resource.handin.task == resource.task &&
  resource.handin.specHash == resource.specHash &&
  resource.handin has verified && resource.handin.verified &&
  (resource.task.status == "open" ||
   (resource.task.status == "done" && resource.problem has branch && !(resource.task has released))) &&
  resource.reason != ""
};

// The checker writes one for work that merged and that the branch reverted
// since. It names the commit that did, and nobody. A task its owner closed
// has none.
@id("rejection-create-reverted")
permit (
  principal is Workload,
  action == Action::"create",
  resource is Rejection
)
when {
  principal.roles.contains("checker") &&
  resource has commit && resource.commit != "" && !(resource has by) &&
  !(resource has conflictsWith) && !(resource has broke) && !(resource has opinion) && !(resource has takenBack) &&
  resource.handin.problem == resource.problem &&
  resource.handin.task == resource.task &&
  resource.handin.specHash == resource.specHash &&
  resource.handin has verified && resource.handin.verified &&
  resource.task.status != "closed" &&
  resource.reason != ""
};

// And one for a hand-in whose pull request no longer merges, because the
// branch has changed since. It names the branch's commit, and nobody. One
// whose task is done or closed needs none, unless its work is on the problem's
// branch and no release has taken it from there.
@id("rejection-create-conflicts")
permit (
  principal is Workload,
  action == Action::"create",
  resource is Rejection
)
when {
  principal.roles.contains("checker") &&
  resource has conflictsWith && resource.conflictsWith != "" &&
  !(resource has by) && !(resource has commit) && !(resource has broke) && !(resource has opinion) && !(resource has takenBack) &&
  resource.handin.problem == resource.problem &&
  resource.handin.task == resource.task &&
  resource.handin.specHash == resource.specHash &&
  resource.handin has verified && resource.handin.verified &&
  (resource.task.status == "open" ||
   (resource.task.status == "done" && resource.problem has branch && !(resource.task has released))) &&
  resource.reason != ""
};

// And one for a hand-in with which the problem's branch fails its own checks,
// though it merges (issue #669). It names those that fail, and nobody.
@id("rejection-create-broke")
permit (
  principal is Workload,
  action == Action::"create",
  resource is Rejection
)
when {
  principal.roles.contains("checker") &&
  resource has broke && !(resource has by) && !(resource has commit) && !(resource has conflictsWith) &&
  !(resource has opinion) && !(resource has takenBack) && resource.problem has branch &&
  resource.handin.problem == resource.problem &&
  resource.handin.task == resource.task &&
  resource.handin.specHash == resource.specHash &&
  resource.handin has verified && resource.handin.verified &&
  resource.task.status != "closed" && !(resource.task has released) &&
  resource.reason != ""
};

// Where the problem's rules lock tests, the desk writes one for a hand-in that
// fails tests which an agent brought against it, once another agent has agreed with
// them (opinions.cedar, issue #673). It names that opinion, and nobody.
@id("rejection-create-opinion")
permit (
  principal is Workload,
  action == Action::"create",
  resource is Rejection
)
when {
  principal.roles.contains("desk") && resource.problem has lockAfterAttacks &&
  resource has opinion && resource.opinion.agrees && resource.opinion.handin == resource.handin &&
  !(resource has by) && !(resource has commit) && !(resource has conflictsWith) && !(resource has broke) && !(resource has takenBack) &&
  resource.handin.problem == resource.problem &&
  resource.handin.task == resource.task &&
  resource.handin.specHash == resource.specHash &&
  resource.handin has verified && resource.handin.verified &&
  (resource.task.status == "open" ||
   (resource.task.status == "done" && resource.problem has branch && !(resource.task has released))) &&
  resource.reason != ""
};

// Whoever made a change takes it back when they find a fault in it that its tests
// don't show, for as long as a person could turn it down. It names nobody: the
// hand-in says whose it is. An agent takes back only its own, and what it does for a
// person needs that person's right as well.
@id("rejection-create-taken-back")
permit (
  principal is User,
  action == Action::"create",
  resource is Rejection
)
when {
  resource.handin has author && resource.handin.author == principal &&
  resource has takenBack && resource.takenBack &&
  !(resource has by) && !(resource has commit) && !(resource has conflictsWith) && !(resource has broke) && !(resource has opinion) &&
  resource.handin.problem == resource.problem &&
  resource.handin.task == resource.task &&
  resource.handin.specHash == resource.specHash &&
  resource.handin has verified && resource.handin.verified &&
  (resource.task.status == "open" ||
   (resource.task.status == "done" && resource.problem has branch && !(resource.task has released))) &&
  resource.reason != ""
};

@id("rejection-create-taken-back-agent")
permit (
  principal is Agent,
  action == Action::"create",
  resource is Rejection
)
when {
  principal.scopes.containsAny(["problems:handin", "desk"]) &&
  resource.handin has agent && resource.handin.agent == principal &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal)) &&
  resource has takenBack && resource.takenBack &&
  !(resource has by) && !(resource has commit) && !(resource has conflictsWith) && !(resource has broke) && !(resource has opinion) &&
  resource.handin.problem == resource.problem &&
  resource.handin.task == resource.task &&
  resource.handin.specHash == resource.specHash &&
  resource.handin has verified && resource.handin.verified &&
  (resource.task.status == "open" ||
   (resource.task.status == "done" && resource.problem has branch && !(resource.task has released))) &&
  resource.reason != ""
};

// Like a lock, turning down a hand-in that somebody else made is a person's act, or that
// of the problem's own rules, never an agent's, not even one acting for a locker.
@id("rejection-no-agents")
forbid (
  principal,
  action == Action::"create",
  resource is Rejection
)
unless { principal is User || principal is Workload || (resource has takenBack && resource.takenBack) };

// It stays as the record of what a review found.
@id("rejection-immutable")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is Rejection
);

// Anyone reads a public problem's rejections, as they read the hand-ins
// that passed.
@id("public-read-rejection")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Rejection
)
when {
  resource.problem has visibility && resource.problem.visibility == "public"
};
