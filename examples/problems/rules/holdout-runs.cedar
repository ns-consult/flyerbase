// Holdout runs: what a holdout's hidden tests made of one hand-in, in one
// of the holdout's three slots. Only the checker writes them, in the same
// transaction as the hand-in's verdict, so the runs counted are exactly
// the ones a contributor learned something from. Only the problem's owner
// and lockers read them, and the checker: a run says which hidden tests
// ran and what they printed.

@id("holdout-run-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is HoldoutRun
)
when {
  resource.problem.owner == principal || resource.problem.lockers.contains(principal)
};

// The run must name the hand-in it judged, on the same task and problem.
@id("holdout-run-checker-create")
permit (
  principal is Workload,
  action == Action::"create",
  resource is HoldoutRun
)
when {
  principal.roles.contains("checker") &&
  resource.handin.task == resource.task &&
  resource.handin.problem == resource.problem
};

@id("holdout-run-checker-only")
forbid (
  principal,
  action == Action::"create",
  resource is HoldoutRun
)
unless { principal is Workload && principal.roles.contains("checker") };

@id("holdout-run-checker-only-service")
forbid (
  principal is Workload,
  action,
  resource is HoldoutRun
)
unless { principal.roles.contains("checker") };

@id("holdout-run-immutable")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is HoldoutRun
);
