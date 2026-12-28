// Tasks: small, checkable pieces of a problem.

@id("task-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Task
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

// The owner splits the problem into open tasks.
@id("task-create-owner")
permit (
  principal is User,
  action == Action::"create",
  resource is Task
)
when {
  (resource.problem.owner == principal || (resource.problem has owners && resource.problem.owners.contains(principal))) &&
  resource.status == "open"
};

// A product owner adds items too, in their own name (issue #1092). Renaming and closing
// them stays with the owners.
@id("task-create-product-owner")
permit (
  principal is User,
  action == Action::"create",
  resource is Task
)
when {
  resource.problem has productOwners && resource.problem.productOwners.contains(principal) &&
  resource has by && resource.by == principal && resource.status == "open"
};

// Nobody says that somebody else added an item. An agent names its person, for whom the
// rule is checked as well.
@id("task-by")
forbid (
  principal,
  action == Action::"create",
  resource is Task
)
when {
  resource has by &&
  !((principal is User && resource.by == principal) || (principal is Agent && principal has onBehalfOf))
};

// A lead agent plans tasks: for an owner or a product owner, or as a house agent. It names
// itself as the task's lead, so it can't be the lock assistant that
// attacks the task's specs.
@id("agent-plan-task")
permit (
  principal is Agent,
  action == Action::"create",
  resource is Task
)
when {
  principal.scopes.contains("problems:plan") && resource.status == "open" &&
  resource has lead && resource.lead == principal &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

// An item that is too big for one change is made in parts (issue #674). The desk adds
// them, once somebody who may has said yes to those (splits.cedar). They name no lead:
// whoever named them has written none of their tests, and may attack those.
@id("task-part-desk")
permit (
  principal is Workload,
  action == Action::"create",
  resource is Task
)
when {
  principal.roles.contains("desk") && resource.status == "open" &&
  resource has partOf && resource.partOf.problem == resource.problem && resource.partOf.status == "open"
};

@id("task-part-only-desk")
forbid (
  principal,
  action == Action::"create",
  resource is Task
)
when { resource has partOf || resource has after }
unless { principal is Workload && principal.roles.contains("desk") };

@id("agent-read-task")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Task
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

// The owner renames or closes a task; the desk and checker mark it done.
@id("task-update-owner")
permit (
  principal is User,
  action == Action::"update",
  resource is Task
)
when {
  (resource.problem.owner == principal || (resource.problem has owners && resource.problem.owners.contains(principal)))
};

@id("task-update-service")
permit (
  principal is Workload,
  action == Action::"update",
  resource is Task
)
when { principal.roles.contains("desk") || principal.roles.contains("checker") };

// A task's statement and problem never change: a changed task is a new task.
@id("task-fields")
forbid (
  principal,
  action == Action::"update",
  resource is Task
)
unless { context has updateMask && ["title", "status", "released", "releasedAt"].containsAll(context.updateMask) };

// Only the checker says in which commit of the main branch a task's work went
// out, since it looks for it there (issue #671).
@id("task-released")
forbid (
  principal,
  action == Action::"update",
  resource is Task
)
when { context has updateMask && context.updateMask.containsAny(["released", "releasedAt"]) }
unless { principal is Workload && principal.roles.contains("checker") };

@id("task-create-unreleased")
forbid (
  principal,
  action == Action::"create",
  resource is Task
)
when { resource has released };

// Anyone reads a public problem's tasks.
@id("public-read-task")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Task
)
when {
  resource.problem has visibility && resource.problem.visibility == "public"
};
