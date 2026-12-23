// A note belongs to the person who wrote it. Anyone may read a note its
// owner has shared; only the owner may read the rest, change or delete it.

@id("note-read")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Note
)
when { resource has shared && resource.shared };

@id("note-read-own")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Note
)
when { resource.owner == principal };

@id("note-write-own")
permit (
  principal is User,
  action in [Action::"create", Action::"update", Action::"delete"],
  resource is Note
)
when { resource.owner == principal };
