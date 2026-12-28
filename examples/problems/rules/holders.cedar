// Holders: how many leases a person has on a problem. held = claimed -
// released. The desk bumps claimed by one in the same transaction as each
// lease, so a forbid on the old count caps what anyone holds. The limit
// is the problem's maxLeases, or 5.

@id("holder-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Holder
)
when {
  resource.holder == principal || resource.problem.owner == principal ||
  (resource.problem has owners && resource.problem.owners.contains(principal))
};

@id("holder-desk-write")
permit (
  principal is Workload,
  action in [Action::"create", Action::"update"],
  resource is Holder
)
when { principal.roles.contains("desk") };

@id("holder-desk-only")
forbid (
  principal,
  action in [Action::"create", Action::"update", Action::"delete"],
  resource is Holder
)
unless { principal is Workload && principal.roles.contains("desk") };

@id("holder-fields")
forbid (
  principal,
  action == Action::"update",
  resource is Holder
)
unless { context has updateMask && ["claimed", "released"].containsAll(context.updateMask) };

// A new holder starts at no more than the limit.
@id("holder-cap-create")
forbid (
  principal,
  action == Action::"create",
  resource is Holder
)
unless {
  resource.released >= 0 && resource.claimed >= resource.released &&
  resource.claimed - resource.released <=
    (if resource.problem has maxLeases then resource.problem.maxLeases else 5)
};

// No new claim while a person already holds the limit.
@id("holder-cap")
forbid (
  principal,
  action == Action::"update",
  resource is Holder
)
when {
  context has updateMask && context.updateMask.contains("claimed") &&
  resource.claimed - resource.released >=
    (if resource.problem has maxLeases then resource.problem.maxLeases else 5)
};
