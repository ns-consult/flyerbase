// People share the board: anyone signed in reads, adds, changes and deletes.
@id("people")
permit (
  principal is User,
  action in [Action::"get", Action::"list", Action::"create", Action::"update", Action::"delete"],
  resource is Item
);

// The assistant works on the board too. It acts for a person, so it can never
// do more than that person may.
@id("assistant")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list", Action::"create", Action::"update"],
  resource is Item
);

// It never deletes. It has to ask, and a person decides.
@id("assistant-never-deletes")
forbid (
  principal is Agent,
  action == Action::"delete",
  resource is Item
);
