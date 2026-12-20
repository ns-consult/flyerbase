// The bridge's narrow policy (docs/migrating-from-firebase.md, "3. Mirror"):
// the firebase-bridge workload mirrors documents and keeps its ledger. It
// reads and lists what it compares against.
@id("bridge-mirror")
permit (
  principal is Workload,
  action in [Action::"get", Action::"list", Action::"create", Action::"update", Action::"delete"],
  resource
)
when { principal.roles.contains("firebase-bridge") };

// Anyone signed in may write items directly: the "native" writes of the
// later stages, which the ledger never sees.
@id("native-items")
permit (
  principal is User,
  action in [Action::"get", Action::"create", Action::"update", Action::"delete"],
  resource is Item
);
