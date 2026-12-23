// Problems, and the rules that hold on every problem document.

// Members and the owner read the problem.
@id("problem-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Problem
)
when { resource.owner == principal || resource.members.contains(principal) };

// A signed-in person opens a problem as its owner.
@id("problem-create")
permit (
  principal is User,
  action == Action::"create",
  resource is Problem
)
when { principal.emailVerified && resource.owner == principal };

// The owner edits who takes part and the lease limit, never the owner.
@id("problem-update-owner")
permit (
  principal is User,
  action == Action::"update",
  resource is Problem
)
when { resource.owner == principal };

@id("problem-fields")
forbid (
  principal,
  action == Action::"update",
  resource is Problem
)
unless {
  context has updateMask &&
  ["title", "description", "members", "lockers", "houseAgents", "maxLeases"].containsAll(context.updateMask)
};

// An agent reads a problem with the read scope, either for a person (who
// must be able to read it too) or as one of the problem's house agents.
@id("agent-read-problem")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Problem
)
when {
  principal.scopes.contains("problems:read") &&
  (principal has onBehalfOf || resource.houseAgents.contains(principal))
};

// The desk and the checker read every problem document.
@id("service-read")
permit (
  principal is Workload,
  action in [Action::"get", Action::"list"],
  resource
)
when { principal.roles.contains("desk") || principal.roles.contains("checker") };

// Loop and depth control: no agent acts more than three agents deep.
@id("agent-hop-limit")
forbid (
  principal is Agent,
  action,
  resource
)
when { principal.hops > 3 };

// Agents never delete.
@id("agent-no-delete")
forbid (
  principal is Agent,
  action == Action::"delete",
  resource
);
