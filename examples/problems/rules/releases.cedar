// Releases: a lease given back or expired, and why. The desk writes them
// with the holder's released count; they are never changed.

@id("release-read")
permit (
  principal is User,
  action in [Action::"get", Action::"list"],
  resource is Release
)
when {
  resource.problem.owner == principal || resource.problem.members.contains(principal) ||
  resource.problem.lockers.contains(principal)
};

@id("release-desk-create")
permit (
  principal is Workload,
  action == Action::"create",
  resource is Release
)
when { principal.roles.contains("desk") };

@id("release-desk-only")
forbid (
  principal,
  action == Action::"create",
  resource is Release
)
unless { principal is Workload && principal.roles.contains("desk") };

@id("release-immutable")
forbid (
  principal,
  action in [Action::"update", Action::"delete"],
  resource is Release
);

// Anyone reads why a public problem's leases ended.
@id("public-read-release")
permit (
  principal,
  action in [Action::"get", Action::"list"],
  resource is Release
)
when {
  resource.problem has visibility && resource.problem.visibility == "public"
};
