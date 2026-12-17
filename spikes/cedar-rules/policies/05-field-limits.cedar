// Rule 5. Field-level write limits.
// Firebase: allow update: if request.resource.data.diff(resource.data)
//   .affectedKeys().hasOnly(['title', 'body', 'visibility']);
// The Data API computes the update mask and passes it in context.
// A forbid beats every permit, including the owner and moderator rules.
@id("post-field-limits")
forbid (
  principal,
  action == Action::"update",
  resource is Post
)
unless {
  context has updateMask &&
  ["title", "body", "visibility", "published"].containsAll(context.updateMask)
};

// Moderators may only touch `published`.
@id("moderator-field-limits")
forbid (
  principal is User,
  action == Action::"update",
  resource is Post
)
when {
  principal.roles.contains("moderator") &&
  !principal.roles.contains("admin") &&
  resource.owner != principal &&
  !(context has updateMask && ["published"].containsAll(context.updateMask))
};
