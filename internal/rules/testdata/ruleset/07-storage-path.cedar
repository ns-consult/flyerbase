// Rule 7. Storage path rule.
// Firebase: match /users/{uid}/{allPaths=**} {
//   allow read: if request.auth.uid == uid;
//   allow write: if request.auth.uid == uid
//     && request.resource.size < 5 * 1024 * 1024
//     && request.resource.contentType.matches('image/.*');
// }
// The RuleSet declares the template users/{owner}/**. The Storage API binds
// {owner} to the `owner` attribute; Cedar cannot interpolate ids into strings.
@id("storage-user-read")
permit (
  principal is User,
  action == Action::"readObject",
  resource in Folder::"users"
)
when { resource has owner && resource.owner == principal };

@id("storage-user-write")
permit (
  principal is User,
  action == Action::"writeObject",
  resource in Folder::"users"
)
when {
  resource has owner && resource.owner == principal &&
  resource.size < 5242880 &&
  resource.contentType like "image/*"
};

// Firebase's write also covers deletes (request.resource == null). Flyerbase
// names the delete on its own, so a rule can allow one without the other.
@id("storage-user-delete")
permit (
  principal is User,
  action == Action::"deleteObject",
  resource in Folder::"users"
)
when { resource has owner && resource.owner == principal };
