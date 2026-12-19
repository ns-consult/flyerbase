// Only in the hosted demo (deploy/demo): the demo's host clears out old
// events, so one visitor's flyers don't clash with the next visitor's.
@id("demo-host-sweep")
permit (
  principal is Workload,
  action in [Action::"list", Action::"get", Action::"delete"],
  resource is Event
)
when { principal.roles.contains("demo-host") };
