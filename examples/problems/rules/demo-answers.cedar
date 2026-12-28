// Answers to demos: what a problem's owner says about the demo of a change on the branch
// that the problem's work collects on (issue #1094), that it is what they meant or what is
// missing. It approves no release. The newest record of a hand-in counts, and nobody
// changes what was said. Where the change is to be fixed first, a rejection is written in
// the same commit (rejections.cedar).

@id("demo-answer-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is DemoAnswer
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

@id("agent-read-demo-answer")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is DemoAnswer
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

// Only the owner, in their own name, for a hand-in that passed.
@id("demo-answer-create")
permit (
  principal is User,
  action == Action::"create",
  resource is DemoAnswer
)
when {
  resource.by == principal &&
  (resource.problem.owner == principal || (resource.problem has owners && resource.problem.owners.contains(principal))) &&
  resource.problem has branch &&
  resource.handin.problem == resource.problem &&
  resource.handin.task == resource.task &&
  resource.handin has verified && resource.handin.verified &&
  (if resource.fits then !(resource has follows) else resource has follows) &&
  resource.task.status != "closed" && !(resource.task has released)
};

// Only a person knows what they meant, so no agent says it, not even one acting for the
// owner.
@id("demo-answer-people-only")
forbid (
  principal,
  action == Action::"create",
  resource is DemoAnswer
)
unless { principal is User };

@id("demo-answer-immutable")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is DemoAnswer
);

// Anyone sees what was said on a public problem, as they see what passed.
@id("public-read-demo-answer")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is DemoAnswer
)
when { resource.problem has visibility && resource.problem.visibility == "public" };
