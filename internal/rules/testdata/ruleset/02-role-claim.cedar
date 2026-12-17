// Rule 2. Role claim.
// Firebase: allow read, update, delete: if request.auth.token.admin == true;
// Moderators may unpublish (update) but not delete.
@id("role-admin")
permit (
  principal is User,
  action in [Action::"get", Action::"list", Action::"update", Action::"delete"],
  resource is Post
)
when { principal.roles.contains("admin") };

@id("role-moderator")
permit (
  principal is User,
  action in [Action::"get", Action::"update"],
  resource is Post
)
when { principal.roles.contains("moderator") };
