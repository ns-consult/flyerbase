// Summaries: where a problem stands, in a few sentences from one of its
// house agents (issue #364). The desk writes each one for the agent, and
// nobody changes them, so the problem's status feed shows what the agent
// said, who said it and when. Whoever reads the problem reads them.

@id("summary-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Summary
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

@id("agent-read-summary")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Summary
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

// The summary's agent must be one of the problem's house agents, whom its
// owner names.
@id("summary-desk-create")
permit (
  principal is Workload,
  action == Action::"create",
  resource is Summary
)
when { principal.roles.contains("desk") && resource.problem.houseAgents.contains(resource.agent) };

@id("summary-desk-only")
forbid (
  principal,
  action == Action::"create",
  resource is Summary
)
unless { principal is Workload && principal.roles.contains("desk") };

@id("summary-immutable")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is Summary
);

// Anyone reads a public problem's summaries, as they read the problem.
@id("public-read-summary")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Summary
)
when { resource.problem has visibility && resource.problem.visibility == "public" };
