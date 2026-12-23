// Holdouts: a task's hidden tests (issue #345). A spec pins one by hash,
// and the checker runs it on at most three hand-ins. Contributors never
// read one, and neither do agents or the desk: only the problem's owner
// and lockers, and the checker. Create-only, like specs: different hidden
// tests are a new holdout, and the spec that pins them a new spec.

@id("holdout-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Holdout
)
when {
  resource.problem.owner == principal || resource.problem.lockers.contains(principal)
};

// The problem's owner or a locker writes a holdout under their own name,
// for an open task of the same problem.
@id("holdout-create")
permit (
  principal is User,
  action == Action::"create",
  resource is Holdout
)
when {
  (resource.problem.owner == principal || resource.problem.lockers.contains(principal)) &&
  resource.writer == principal &&
  resource.task.problem == resource.problem && resource.task.status == "open"
};

// A person's own agent may write their holdout for them, and names itself
// on it; holdout-create applies to the person too. A house agent never
// writes one, since it may work the task, and no agent reads one back.
@id("agent-create-holdout")
permit (
  principal is Agent,
  action == Action::"create",
  resource is Holdout
)
when {
  principal has onBehalfOf &&
  principal.scopes.containsAny(["problems:spec", "desk"]) &&
  resource has agent && resource.agent == principal
};

// The desk serves contributors, so of the platform's services only the
// checker reads hidden tests.
@id("holdout-checker-only-service")
forbid (
  principal is Workload,
  action,
  resource is Holdout
)
unless { principal.roles.contains("checker") };

@id("holdout-immutable")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is Holdout
);
