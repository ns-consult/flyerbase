// Rule 3. Shared-with.
// Firebase: allow read: if request.auth.uid in resource.data.readers;
// Time limits on the share are rule 10, so this rule only applies to shares
// that have no expiry.
@id("shared-with")
permit (
  principal is User,
  action == Action::"get",
  resource is Post
)
when { resource.readers.contains(principal) && !(resource has sharedUntil) };
