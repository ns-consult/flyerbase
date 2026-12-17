// Rule 1. Owner-only.
// Firebase: allow read, update, delete: if request.auth.uid == resource.data.ownerId;
//           allow create: if request.auth.uid == request.resource.data.ownerId;
// For create the PEP passes the proposed document as the resource.
@id("owner-only")
permit (
  principal is User,
  action in [Action::"get", Action::"list", Action::"create", Action::"update", Action::"delete"],
  resource is Post
)
when { resource.owner == principal };
