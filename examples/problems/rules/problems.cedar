// Problems, and the rules that hold on every problem document.

// The owner, members and lockers read the problem. A locker needn't be a
// member: they read what members do, here and in every collection, so they
// can work the lock queue, and take no tasks.
@id("problem-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Problem
)
when {
  resource.owner == principal || resource.members.contains(principal) ||
  resource.lockers.contains(principal)
};

// Anyone reads a public problem, signed in or not. Visibility never widens
// who writes: everything below still needs the owner, a member, a locker
// or a house agent.
@id("public-read-problem")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Problem
)
when { resource has visibility && resource.visibility == "public" };

// A signed-in person with the problem-owner role opens a problem as its
// owner. An operator grants the role (Auth API accounts:setClaims), so a
// public site doesn't let every visitor open problems.
@id("problem-create")
permit (
  principal is User,
  action == Action::"create",
  resource is Problem
)
when {
  principal.emailVerified && principal.roles.contains("problem-owner") &&
  resource.owner == principal && !(resource has owners) && !(resource has productOwners)
};

// A problem may have more owners than whoever opened it (issue #337): owners are people
// that one of its owners made one too, who may do all that the owner may. Each is also
// a member and a locker, so what those read, they read. Nobody opens a problem with
// some, and nobody replaces or removes the one who opened it.
//
// A product owner is a member who adds items to the problem as well (issue #1092,
// tasks.cedar), and may do nothing else that members can't.
//
// An owner edits who takes part, the lease and attempt limits, the token
// budget and how often it renews, whether its rules lock tests without a person,
// the branch that its hand-ins collect on, whether members' changes wait for a yes
// before they get there, the epics that group its tasks, and who may read the
// problem, never the owner.
@id("problem-update-owner")
permit (
  principal is User,
  action == Action::"update",
  resource is Problem
)
when { resource.owner == principal || (resource has owners && resource.owners.contains(principal)) };

// A service that keeps boards for groups of people (flyerbase-boards) makes their
// problems, and keeps to who belongs to them. No other service has this role.
@id("problem-boards-write")
permit (
  principal is Workload,
  action in [Action::"create", Action::"update"],
  resource is Problem
)
when { principal.roles.contains("boards") && resource has untested && resource.untested };

@id("problem-untested-boards-only")
forbid (
  principal,
  action == Action::"create",
  resource is Problem
)
when { resource has untested }
unless { principal is Workload && principal.roles.contains("boards") };

@id("problem-fields")
forbid (
  principal,
  action == Action::"update",
  resource is Problem
)
unless {
  context has updateMask &&
  ["title", "description", "members", "owners", "productOwners", "lockers", "houseAgents", "maxLeases", "maxAttempts", "budget", "budgetPer", "budgetCounts",
   "lockAfterAttacks", "closeGaps", "branch", "holdMembers", "epics", "visibility"]
    .containsAll(context.updateMask)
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
  principal.scopes.containsAny(["problems:read", "desk"]) &&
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
@id("problem-agent-hop-limit")
forbid (
  principal is Agent,
  action,
  resource
)
when { principal.hops > 3 };

// Agents never delete.
@id("problem-agent-no-delete")
forbid (
  principal is Agent,
  action == Action::"delete",
  resource
);
