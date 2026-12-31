// Beside examples/flyer-triage/rules in hack/region-drill.sh: owners may delete their flyers.
@id("flyer-delete-own")
permit (
  principal is User,
  action == Action::"deleteObject",
  resource in Folder::"flyers"
)
when { resource has owner && resource.owner == principal };
