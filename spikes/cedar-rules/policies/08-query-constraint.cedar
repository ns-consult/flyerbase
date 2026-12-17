// Rule 8. Query constraint.
// Firebase: allow list: if request.query.limit <= 50 && resource.data.published == true;
// For a list, the resource is unknown. The rules engine partially evaluates
// with the resource left unknown and returns the residual
// (resource.published == true) for the Data API to turn into a filter.
@id("list-published")
permit (
  principal,
  action == Action::"list",
  resource is Post
)
when { context has limit && context.limit <= 50 && resource.published };

@id("list-page-cap")
forbid (
  principal,
  action == Action::"list",
  resource
)
unless { context has limit && context.limit <= 50 };
