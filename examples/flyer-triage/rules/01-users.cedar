// What people may do with their own flyers and events.

// Upload flyer images under flyers/{uid}/, images up to 10 MiB.
@id("flyer-upload")
permit (
  principal is User,
  action == Action::"writeObject",
  resource in Folder::"flyers"
)
when {
  resource has owner && resource.owner == principal &&
  resource.size < 10485760 &&
  resource.contentType like "image/*"
};

@id("flyer-read-own")
permit (
  principal is User,
  action == Action::"readObject",
  resource in Folder::"flyers"
)
when { resource has owner && resource.owner == principal };

// Everyone may read their own events; approvers may read all of them.
@id("event-read-own")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Event
)
when { resource.owner == principal || principal.roles.contains("approver") };

// A new event starts pending and unpublished, owned by its creator.
@id("event-create-own")
permit (
  principal is User,
  action == Action::"create",
  resource is Event
)
when {
  resource.owner == principal && resource.status == "pending" &&
  !(resource has published && resource.published)
};

// Owners may correct what was read off the flyer. Status, flags and
// publishing belong to the checker and the publisher (03-field-limits).
@id("event-edit-own")
permit (
  principal is User,
  action == Action::"update",
  resource is Event
)
when { resource.owner == principal };

@id("event-delete-own")
permit (
  principal is User,
  action == Action::"delete",
  resource is Event
)
when { resource.owner == principal };
