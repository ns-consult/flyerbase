// Rule 10. Time-boxed access.
// Firebase: allow get: if request.auth.uid in resource.data.readers
//   && request.time < resource.data.sharedUntil;
// `now` is set by the rules engine, never by the caller.
@id("time-boxed-share")
permit (
  principal is User,
  action == Action::"get",
  resource is Post
)
when {
  resource has sharedUntil &&
  resource.readers.contains(principal) &&
  context.now < resource.sharedUntil
};
