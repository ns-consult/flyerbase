// Specs: versions of a task's tests. Create-only, so a spec someone has
// locked cannot be edited; a new version is a new spec and needs its own lock.

@id("spec-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Spec
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

// A member writes a spec under their own name, for an open task of the
// same problem.
@id("spec-create-member")
permit (
  principal is User,
  action == Action::"create",
  resource is Spec
)
when {
  (resource.problem.owner == principal || resource.problem.members.contains(principal)) &&
  resource has writer && resource.writer == principal &&
  resource.task.problem == resource.problem && resource.task.status == "open"
};

// Where members' changes wait for the owner's look, members write no tests: the
// problem's rules may lock those without a person, and other people's agents run them
// before the owner has looked at anything. The desk still brings a test in a member's
// name that shows what is wrong with a change: that change waits then.
@id("spec-held-members-write-none")
forbid (
  principal,
  action == Action::"create",
  resource is Spec
)
when {
  resource.problem has holdMembers && resource.problem.holdMembers &&
  resource has writer && !(resource has against) &&
  !(resource.problem.owner == resource.writer || (resource.problem has owners && resource.problem.owners.contains(resource.writer)))
};

// An agent drafts a spec, names itself on it, and names the model it ran
// as its token's revision says, so a lock assistant of another model
// family can be found for it. For a person, that person must be the
// writer (spec-create-member applies to them too). A house agent's spec
// has no writer.
@id("agent-create-spec")
permit (
  principal is Agent,
  action == Action::"create",
  resource is Spec
)
when {
  principal.scopes.containsAny(["problems:spec", "desk"]) &&
  resource has agent && resource.agent == principal &&
  resource has model && resource.model == principal.revision &&
  resource.task.problem == resource.problem && resource.task.status == "open" &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

// A model is the drafting agent's: a spec no agent drafted names none.
@id("spec-model-needs-agent")
forbid (
  principal,
  action == Action::"create",
  resource is Spec
)
when { resource has model && !(resource has agent) };

@id("house-agent-spec-has-no-writer")
forbid (
  principal is Agent,
  action == Action::"create",
  resource is Spec
)
when { !(principal has onBehalfOf) && resource has writer };

// An agent that reads a change which passed can bring a version that shows what
// is wrong with it (issue #673). The desk writes that one, in the agent's name,
// once it has checked that the agent may read the change and that the version only
// adds to the one that the change passed. The task can be done by then: the
// change waits on the problem's branch, and no release has taken it yet.
@id("spec-against-create-desk")
permit (
  principal is Workload,
  action == Action::"create",
  resource is Spec
)
when {
  principal.roles.contains("desk") && resource.problem has lockAfterAttacks &&
  resource has agent && resource has model && resource has against && resource has adds &&
  resource.against.problem == resource.problem && resource.against.task == resource.task &&
  resource.against has verified && resource.against.verified &&
  resource.adds.task == resource.task && resource.adds.hash == resource.against.specHash &&
  resource.task.problem == resource.problem && !(resource.task has released) &&
  (resource.task.status == "open" || (resource.task.status == "done" && resource.problem has branch))
};

@id("spec-against-desk-only")
forbid (
  principal,
  action == Action::"create",
  resource is Spec
)
when { resource has against || resource has adds }
unless { principal is Workload && principal.roles.contains("desk") };

// Whoever made a change doesn't write the tests that it is judged by, as in
// readings.cedar.
@id("spec-against-not-the-maker")
forbid (
  principal,
  action == Action::"create",
  resource is Spec
)
when {
  resource has against &&
  ((resource has agent && resource.against has agent && resource.against.agent == resource.agent) ||
   (resource has writer && resource.against has author && resource.against.author == resource.writer &&
    !(resource.problem.owner == resource.writer || (resource.problem has owners && resource.problem.owners.contains(resource.writer)))))
};

@id("agent-read-spec")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Spec
)
when {
  principal.scopes.containsAny(["problems:read", "desk"]) &&
  (principal has onBehalfOf || resource.problem.houseAgents.contains(principal))
};

@id("spec-immutable")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is Spec
);

// Anyone reads a public problem's specs. Holdouts are never in a spec.
@id("public-read-spec")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Spec
)
when {
  resource.problem has visibility && resource.problem.visibility == "public"
};
