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
