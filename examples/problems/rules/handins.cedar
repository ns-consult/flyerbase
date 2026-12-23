// Hand-ins: attempts at a task. Private to their author (or the house
// agent that made one) and the checker until the checker marks them
// verified; then every member and locker may read them.

@id("handin-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Handin
)
when {
  (resource has author && resource.author == principal) ||
  ((resource has verified && resource.verified) &&
   (resource.problem.owner == principal || resource.problem.members.contains(principal) ||
    resource.problem.lockers.contains(principal)))
};

@id("agent-read-handin")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Handin
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf ||
   (resource.problem.houseAgents.contains(principal) &&
    ((resource has agent && resource.agent == principal) ||
     (resource has verified && resource.verified))))
};

// A member hands in under their own name, for an open task.
@id("handin-create-member")
permit (
  principal is User,
  action == Action::"create",
  resource is Handin
)
when {
  (resource.problem.owner == principal || resource.problem.members.contains(principal)) &&
  resource has author && resource.author == principal &&
  resource.task.problem == resource.problem && resource.task.status == "open"
};

// An agent hands in and names itself. For a person, the person is the
// author (handin-create-member applies to them too); a house agent's
// hand-in has no author.
@id("agent-create-handin")
permit (
  principal is Agent,
  action == Action::"create",
  resource is Handin
)
when {
  principal.scopes.containsAny(["problems:handin", "desk"]) &&
  resource has agent && resource.agent == principal &&
  resource.task.problem == resource.problem && resource.task.status == "open" &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

@id("house-agent-handin-has-no-author")
forbid (
  principal is Agent,
  action == Action::"create",
  resource is Handin
)
when { !(principal has onBehalfOf) && resource has author };

// Nobody hands in something already verified.
@id("handin-born-unverified")
forbid (
  principal,
  action == Action::"create",
  resource is Handin
)
when { resource has verified };

// Only the checker changes a hand-in, and only to mark it verified.
@id("handin-checker-update")
permit (
  principal is Workload,
  action == Action::"update",
  resource is Handin
)
when { principal.roles.contains("checker") };

@id("handin-checker-only")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is Handin
)
unless { principal is Workload && principal.roles.contains("checker") };

@id("handin-fields")
forbid (
  principal,
  action == Action::"update",
  resource is Handin
)
unless { context has updateMask && ["verified"].containsAll(context.updateMask) };

@id("handin-no-delete")
forbid (
  principal,
  action == Action::"delete",
  resource is Handin
);

// Anyone reads a public problem's verified hand-ins. Until the checker
// verifies one it stays with its author.
@id("public-read-handin")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Handin
)
when {
  resource has verified && resource.verified &&
  resource.problem has visibility && resource.problem.visibility == "public"
};
