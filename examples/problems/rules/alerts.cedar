// Alerts: in which browsers a person gets a problem's alerts, when they want
// none, and which they have had (docs/problems.md, "Alerts"). The desk writes
// it when that person says so, as themselves, and when it sends one. Nobody
// else reads it: whoever has a browser's push subscription knows where that
// person is reached. That the desk reads them is service-read.

@id("alerts-desk-write")
permit (
  principal is Workload,
  action in [Action::"create", Action::"update"],
  resource is PersonAlerts
)
when { principal.roles.contains("desk") };

@id("alerts-desk-only")
forbid (
  principal,
  action,
  resource is PersonAlerts
)
unless { principal is Workload && principal.roles.contains("desk") };

// They stay the same person's, on the same problem.
@id("alerts-fields")
forbid (
  principal,
  action == Action::"update",
  resource is PersonAlerts
)
unless { context has updateMask && ["devices", "quiet", "sent"].containsAll(context.updateMask) };

@id("alerts-no-delete")
forbid (
  principal,
  action == Action::"delete",
  resource is PersonAlerts
);
