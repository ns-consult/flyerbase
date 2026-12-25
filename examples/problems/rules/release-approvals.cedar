// Approvals: the yes of a problem's owner to a release with a change (issue #672).
// The change passed its check and waits on the branch that the problem's work
// collects on, and the repository's job takes what is approved to the main branch.
// The newest record of a hand-in counts, so the owner can take a yes back, and
// nobody changes what was said.

@id("release-approval-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is ReleaseApproval
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

@id("agent-read-release-approval")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is ReleaseApproval
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

// Only the owner, in their own name, for a hand-in that passed and that no release
// has taken yet. A problem without a branch of its own has no releases.
@id("release-approval-create")
permit (
  principal is User,
  action == Action::"create",
  resource is ReleaseApproval
)
when {
  resource.by == principal && resource.problem.owner == principal &&
  resource.problem has branch &&
  resource.handin.problem == resource.problem &&
  resource.handin.task == resource.task &&
  resource.handin has verified && resource.handin.verified &&
  resource.task.status != "closed" && !(resource.task has released)
};

// What goes to the main branch is a person's word, never an agent's, not even that of
// one acting for the owner.
@id("release-approval-no-agents")
forbid (
  principal,
  action == Action::"create",
  resource is ReleaseApproval
)
unless { principal is User };

@id("release-approval-immutable")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is ReleaseApproval
);

// Anyone sees what is approved on a public problem, as they see what passed.
@id("public-read-release-approval")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is ReleaseApproval
)
when { resource.problem has visibility && resource.problem.visibility == "public" };
