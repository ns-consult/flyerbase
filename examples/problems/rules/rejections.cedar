// Rejections: a person's no to a hand-in that passed (issue #344). The
// checker can only say that a hand-in passes its task's tests. Whoever
// reviews the pull request may find that it suits the tests and doesn't do
// what the task asks for. This is where they say so, and why, and the desk
// hands the task out again.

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

// The problem's owner and its lockers turn a hand-in down, in their own
// name. It passed the checker, and its task isn't done yet: work that has
// merged is taken back by reverting it.
@id("rejection-create")
permit (
  principal is User,
  action == Action::"create",
  resource is Rejection
)
when {
  resource.by == principal &&
  (resource.problem.owner == principal || resource.problem.lockers.contains(principal)) &&
  resource.handin.problem == resource.problem &&
  resource.handin.task == resource.task &&
  resource.handin.specHash == resource.specHash &&
  resource.handin has verified && resource.handin.verified &&
  resource.task.status == "open" &&
  resource.reason != ""
};

// Like a lock, it is a person's act, never an agent's, not even one acting
// for a locker.
@id("rejection-people-only")
forbid (
  principal,
  action == Action::"create",
  resource is Rejection
)
unless { principal is User };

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
