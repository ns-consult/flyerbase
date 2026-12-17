// What agents may do. An agent's grant is its delegated scope, which the
// Auth API only ever narrows (own grant ∩ the token it was exchanged from).
// When an agent acts for a user the Data API evaluates the same request
// again as that user, so these rules can only take authority away from
// what the user has: they can never add to it.

// The extractor reads the uploader's flyer and writes an event for them.
@id("agent-read-flyer")
permit (
  principal is Agent,
  action == Action::"readObject",
  resource in Folder::"flyers"
)
when { principal.scopes.contains("flyers:read") };

@id("agent-create-event")
permit (
  principal is Agent,
  action == Action::"create",
  resource is Event
)
when { principal.scopes.contains("events:write") };

// The checker acts as itself, not for a user: people may not set their own
// event's status. It may read every event to compare calendars and may
// write status and flags only (03-field-limits).
@id("agent-read-events")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list"],
  resource is Event
)
when { principal.scopes.contains("events:read") };

@id("agent-check-event")
permit (
  principal is Agent,
  action == Action::"update",
  resource is Event
)
when { principal.scopes.contains("events:check") };

// Loop and depth control: no agent acts more than three agents deep.
@id("agent-hop-limit")
forbid (
  principal is Agent,
  action,
  resource
)
when { principal.hops > 3 };

// Agents never delete and never touch approvals: an approval is a person's.
@id("agent-no-delete")
forbid (
  principal is Agent,
  action == Action::"delete",
  resource
);

@id("agent-no-approvals")
forbid (
  principal is Agent,
  action in [Action::"create", Action::"update", Action::"delete"],
  resource is Approval
);
