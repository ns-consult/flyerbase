// Publishing and human approval (issue #37).
//
// Publishing is an update that sets `published`. Only the publisher
// workload may do it, never on a pending event, and never on a flagged one
// unless the write names a granted approval for that very event.

@id("publisher-read")
permit (
  principal is Workload,
  action in [Action::"get", Action::"list"],
  resource is Event
)
when { principal.roles.contains("publisher") };

@id("publisher-publish")
permit (
  principal is Workload,
  action == Action::"update",
  resource is Event
)
when {
  principal.roles.contains("publisher") &&
  context has updateMask &&
  ["published", "publishedAt"].containsAll(context.updateMask)
};

// Nothing publishes an event the checker has not looked at.
@id("publish-needs-check")
forbid (
  principal,
  action == Action::"update",
  resource is Event
)
when {
  context has updateMask && context.updateMask.contains("published") &&
  resource.status == "pending"
};

// A flagged event needs a person's approval. The approval is an entity the
// rules engine loads from approvals/{id}; a made-up id loads nothing and
// the forbid stands.
@id("publish-flagged-needs-approval")
forbid (
  principal,
  action == Action::"update",
  resource is Event
)
when {
  context has updateMask && context.updateMask.contains("published") &&
  resource.status == "flagged"
}
unless {
  context has approval &&
  context.approval.event == resource &&
  context.approval.decision == "granted"
};

// Approvers record decisions under their own name. Only people with the
// approver role, and never on their own events.
@id("approval-create")
permit (
  principal is User,
  action == Action::"create",
  resource is Approval
)
when {
  principal.roles.contains("approver") &&
  resource.approver == principal &&
  resource.event.owner != principal
};

@id("approval-read")
permit (
  principal,
  action == Action::"get",
  resource is Approval
)
when {
  (principal is User && principal.roles.contains("approver")) ||
  (principal is Workload && principal.roles.contains("publisher"))
};
