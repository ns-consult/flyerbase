// Rule 6. Public read, including signed-out callers.
// Firebase: allow get: if resource.data.visibility == "public" && resource.data.published;
@id("public-read")
permit (
  principal,
  action == Action::"get",
  resource is Post
)
when { resource.visibility == "public" && resource.published };
