// Who may touch which fields of an event. A forbid beats every permit.

// People edit what was read off the flyer, nothing else.
@id("event-user-fields")
forbid (
  principal is User,
  action == Action::"update",
  resource is Event
)
unless {
  context has updateMask &&
  ["title", "start", "end", "venue", "description"].containsAll(context.updateMask)
};

// Agents that update events (the checker) write status and flags only.
@id("event-agent-fields")
forbid (
  principal is Agent,
  action == Action::"update",
  resource is Event
)
unless {
  context has updateMask &&
  ["status", "flags", "checkedAt"].containsAll(context.updateMask)
};
