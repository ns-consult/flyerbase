# Architecture decision records

Small, dated records of decisions that shape Flyerbase. The
[architecture spec](../architecture/spec.md) explains the whole design; an ADR
records one decision, why it was made, and what would make us revisit it.

## Process

1. Copy [`template.md`](template.md) to `NNNN-short-title.md` with the next number.
2. Open a PR with status `Proposed`. Discussion happens on the PR.
3. Merge with status `Accepted` once the decision is made. Link it from the spec
   if it settles one of the open decisions in section 16.
4. Never rewrite an accepted ADR's decision. To change it, write a new ADR that
   supersedes it and set the old one's status to `Superseded by ADR-NNNN`.

Every ADR carries a **reopen condition**: the evidence that would make us change
our minds. Spikes and production data are checked against it.

## Index

| ADR | Decision | Status |
|---|---|---|
| [0001](0001-cedar-plus-openfga.md) | Cedar for rules, OpenFGA for relationships | Accepted |
| [0002](0002-log-first-persistence.md) | The event log is the source of truth | Accepted |
| [0003](0003-nats-jetstream-backbone.md) | NATS JetStream is the event backbone | Accepted |
| [0004](0004-project-basics.md) | Go, Apache 2.0, API group `flyerbase.dev` | Accepted |
| [0005](0005-keycloak-behind-auth-api.md) | Keycloak behind a provider-neutral Auth API | Accepted |
| [0006](0006-trigger-dispatcher.md) | Triggers run on a thin JetStream dispatcher, functions on Knative Serving | Accepted |
| [0007](0007-object-store.md) | SeaweedFS locally, Cloud Storage on GKE, one S3 client | Accepted |
| [0008](0008-functions-from-source.md) | Functions from source with Cloud Native Buildpacks, run on Knative Serving | Accepted |
| [0009](0009-projection-store-postgres-jsonb.md) | The primary projection is PostgreSQL JSONB | Accepted |
| [0010](0010-sync-protocol.md) | Build a thin sync protocol over the commit log | Accepted |
| [0011](0011-rollout-engine.md) | One Flyerbase rollout engine with routers per artifact kind | Accepted |
| [0012](0012-agent-sandbox.md) | Agent-generated code runs in Agent Sandbox pods behind an MCP broker | Accepted |
| [0013](0013-commit-log-sharding.md) | Shard a database's commit log by top-level document | Proposed |
| [0014](0014-erasure.md) | Erase personal data with a ledgered job and a 30 day window | Accepted |
| [0015](0015-swarm-runs.md) | Launch swarms as SwarmRun resources | Proposed |
| [0016](0016-firestore-value-types.md) | Firestore value types as a type map beside plain JSON | Accepted |
| [0017](0017-shared-problems.md) | Shared problems: locked task specs, and a checker that decides | Proposed |
| [0018](0018-wasm-functions-spinkube.md) | WebAssembly functions run as SpinKube SpinApps, outside Knative | Proposed (parked) |
| [0019](0019-cross-project-sharing.md) | Cross-project sharing as read-only grants held by the owning project | Proposed |
| [0020](0020-multi-cluster-placement.md) | Place each env on one named cluster with Argo CD, not Karmada | Proposed |
| [0021](0021-realtime-database-scope.md) | Realtime Database: migrate to documents first, wire protocol only on demand | Proposed |
| [0022](0022-shared-cluster-isolation.md) | Projects share a cluster behind a NATS account, a namespace and a network policy each | Accepted |
| [0023](0023-agents-between-roadmap-and-release.md) | People write the roadmap and approve releases, agents do the rest | Accepted |
| [0024](0024-sleeping-environments.md) | Idle environments sleep behind one front | Accepted |
| [0025](0025-functions-in-hosted-apps.md) | Functions and secrets in hosted apps | Proposed |
