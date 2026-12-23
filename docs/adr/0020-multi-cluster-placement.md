# ADR-0020: Place each env on one named cluster with Argo CD, not Karmada

| | |
|---|---|
| Status | Proposed |
| Date | 2026-12-23 |
| Deciders | Backlog routine (design only; no install until agreed) |
| Issue | #426 |

## Context

Phase 6 ([spec](../architecture/spec.md) section 5) names Karmada "if
multi-cluster placement is needed". Today everything runs on one cluster:

- Argo CD's `envs` ApplicationSet
  ([`deploy/argocd/envs.yaml`](../../deploy/argocd/envs.yaml)) installs one
  `flyerbase-env` release per folder under `deploy/envs/`. Each release goes
  into namespace `fb-{project}-{env}` on `https://kubernetes.default.svc`.
- Cluster-wide pieces are installed once per cluster: NATS JetStream (three
  nodes), CloudNativePG, Knative, Envoy Gateway, cert-manager and the
  Function controller.
- An env's state lives in that cluster. Its commit log is the JetStream
  streams `FB_{PROJECT}_{ENV}_*` on the cluster's NATS. Its projection is a
  CNPG cluster in its namespace, and its archive is in object storage.
- An env's functions are Knative Services in the env's namespace, created by
  the Function controller from `Function` resources in the same release.
- Each env has its own host (`{project}-{env}.{domain}` or its own
  domains), and the edge routes it inside the cluster. Tokens carry
  `aud: fb-{project}-{env}`.

We need to decide three things. First, what is placed on each cluster.
Second, how an env's log and projection stay together. Third, how traffic
finds the env's cluster. We also need to decide whether Karmada or Argo CD
alone should do the placement.

## Decision

**The unit of placement is the env, and an env lives on exactly one
cluster.** Its namespace, chart release, functions, routes, commit log
streams and projection all go together. Nothing of one env is spread over
two clusters.

- **Placement is explicit.** `env.yaml` gets a `cluster` field that names a
  cluster registered in Argo CD. The default is the in-cluster one, so
  today's folders don't change. The `envs` ApplicationSet becomes a matrix:
  the existing git files generator, crossed with a clusters generator that
  matches on the cluster's `flyerbase.dev/cluster` label. It uses the
  selected cluster's `server` as the destination. An operator, or later the
  console, chooses where a project lives. Nothing moves an env by itself.
- **Each cluster is a complete Flyerbase cluster.** It gets the same
  cluster-wide ApplicationSet (NATS, CNPG, Knative, gateway,
  cert-manager, controllers), through a clusters generator over every
  registered cluster. There is no NATS supercluster and no cross-cluster
  Postgres. An env's log and projection share the cluster's NATS and the
  env's own CNPG, exactly as today.
- **Routing is DNS.** Each env's hosts resolve to the gateway of the env's
  cluster, published by the release (external-dns annotations on its
  routes, or records the infra repo writes). There is no global proxy, and
  no request crosses clusters on the data path. Token issuers are already
  per env, so a token for an env is only valid at that env's cluster.
- **Cross-project sharing works unchanged.** A grantee calls the owner's
  public Data API with its own token
  ([ADR-0019](0019-cross-project-sharing.md)). That is the same call
  whether the owner runs in the same cluster or another one.
- **Moving an env is a runbook, not a scheduler.** The steps:
  1. Install the release on the new cluster with its writers off.
  2. Copy the log: a JetStream stream source from the old streams, over a
     leaf node connection, or a restore from the archive.
  3. Rebuild the projection from the log. This is the same replay as a
     resharding (ADR-0013) or a projection rebuild (ADR-0009).
  4. Stop writes on the old cluster, wait for the source to catch up, and
     flip DNS.
  5. Delete the old release.

  It is rare and deliberate, so a person runs it. Writes are refused only
  for the seconds of the final catch-up.

## Alternatives considered

- **Karmada.** Its strengths:
  - Scheduling with `PropagationPolicy`: spread, weighted, or by cluster
    labels and taints.
  - Per-cluster `OverridePolicy`.
  - Failover that reschedules workloads when a cluster goes unhealthy.

  Those fit stateless fleets. A Flyerbase env is stateful at its core: a
  JetStream log and a Postgres projection with volumes. Moving it means
  copying the log and rebuilding the projection, not starting pods
  elsewhere. Karmada's stateful failover (since v1.12) carries a few
  labels across. It does not carry data. Automatic failover would start a
  second writer of the same project in another cluster while the first
  might still be alive. Spreading would split one env's services across
  clusters, which breaks "an env lives in one place".

  What Karmada adds is a second control plane: its own API server and
  etcd, its scheduler, and its controllers. It would sit between Argo CD
  and the clusters, and every chart resource would have to be propagated
  by policy. That is a lot to run, to place one env on one cluster, which
  the matrix generator does in a few lines.
- **Argo CD cluster generators alone, with no per-env choice.** Placing
  every env on every cluster, or picking a cluster by hash, gives no way to
  pin a project to a region or to drain a cluster. Explicit placement in
  `env.yaml` stays reviewable in git, and the ApplicationSet already reads
  that file.
- **Spread an env over clusters (a NATS supercluster with a stretched
  stream, Postgres replicas elsewhere).** This would give cross-region
  failover for one env. But every write would wait on cross-region
  replication, and it doubles what can fail. If a project needs that, it is
  its own design: a disaster-recovery env with a mirrored log, promoted by
  hand.

## Consequences

- **Easier.** A new cluster is "register it in Argo CD and label it". The
  cluster-wide apps follow, and envs land there when their `env.yaml`
  says so. Every cluster has the same shape as today's, so nothing in the
  services changes. Data residency is a placement choice in git.
- **Harder.** Each cluster runs its own NATS, CNPG operator and gateway, so
  the fixed cost per cluster is real. Capacity planning is per cluster,
  because nothing rebalances by itself. A cluster outage takes down every env
  on it until someone restores them elsewhere from the archive, or runs the
  move runbook once the cluster is back.
- **Follow-ups (not filed until this is agreed):**
  - Add the `cluster` field to `env.yaml` and change the `envs`
    ApplicationSet to a matrix, with a check-chart test for an unknown
    cluster name.
  - Install the cluster-wide apps through a clusters generator.
  - Publish DNS for env routes (external-dns, or records in
    flyerbase-infra).
  - Write the env move runbook, with an e2e test that moves an env between
    two kind clusters.

## Reopen condition

Revisit Karmada if any of these comes up:

- More than about ten clusters, where choosing a cluster per env by hand
  becomes the bottleneck. We would notice this as placement PRs and capacity
  questions.
- A need for stateless parts of an env (functions, hosting) to run in more
  clusters than its data, for latency. We would notice this as a request for
  edge functions.
- Karmada gaining failover that moves a JetStream log and a Postgres
  projection safely, with one writer at a time.
