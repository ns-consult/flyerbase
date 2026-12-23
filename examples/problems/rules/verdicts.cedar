// Verdicts: the checker's decision on one hand-in. Only the checker's
// service principal writes them, and nobody changes them.

@id("verdict-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Verdict
)
when {
  (resource has author && resource.author == principal) ||
  (resource.outcome == "pass" &&
   (resource.problem.owner == principal || resource.problem.members.contains(principal) ||
    resource.problem.lockers.contains(principal)))
};

@id("agent-read-verdict")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Verdict
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf ||
   (resource.problem.houseAgents.contains(principal) &&
    ((resource has agent && resource.agent == principal) || resource.outcome == "pass")))
};

// The verdict must match the hand-in it judges and the spec it was checked against.
@id("verdict-checker-create")
permit (
  principal is Workload,
  action == Action::"create",
  resource is Verdict
)
when {
  principal.roles.contains("checker") &&
  resource.handin.task == resource.task &&
  resource.handin.problem == resource.problem &&
  resource.handin.specHash == resource.specHash
};

@id("verdict-checker-only")
forbid (
  principal,
  action == Action::"create",
  resource is Verdict
)
unless { principal is Workload && principal.roles.contains("checker") };

@id("verdict-immutable")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is Verdict
);

// Anyone reads a public problem's passing verdicts. A failing one stays
// with its author and the checker.
@id("public-read-verdict")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Verdict
)
when {
  resource.outcome == "pass" &&
  resource.problem has visibility && resource.problem.visibility == "public"
};
