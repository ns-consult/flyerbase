// Admissions: the yes of a problem's owner, or of one of its owners, to a change that waits on the branch that
// the problem's work collects on (issue #337). A problem with holdMembers has a member's
// change wait for it, since agents start from that branch and run what is there. Every
// problem has one wait that an agent has shown to let something through that should be
// refused. A yes is for one hand-in, or for what was shown of it, so the next one needs
// another, and it is for good: an owner who thinks better of it turns the change down.

@id("admission-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Admission
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

@id("agent-read-admission")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Admission
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

// Only the owner, in their own name, for a hand-in that passed.
@id("admission-create")
permit (
  principal is User,
  action == Action::"create",
  resource is Admission
)
when {
  resource.by == principal &&
  (resource.problem.owner == principal || (resource.problem has owners && resource.problem.owners.contains(principal))) &&
  resource.problem has branch &&
  resource.handin.problem == resource.problem &&
  resource.handin.task == resource.task &&
  resource.handin has verified && resource.handin.verified &&
  resource.task.status != "closed" && !(resource.task has released)
};

// Whether other people's agents get to run a newcomer's code is a person's word, never
// an agent's, not even that of one acting for the owner.
@id("admission-people-only")
forbid (
  principal,
  action == Action::"create",
  resource is Admission
)
unless { principal is User };

@id("admission-immutable")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is Admission
);

// Anyone sees what was let on on a public problem, as they see what passed.
@id("public-read-admission")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Admission
)
when { resource.problem has visibility && resource.problem.visibility == "public" };
