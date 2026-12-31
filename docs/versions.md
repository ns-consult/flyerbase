# What an install runs, and which versions

An install needs programs that others make. These are the versions that our tests run,
in [`deploy/dev/versions.env`](../deploy/dev/versions.env) and `deploy/argocd`, and what you
may run instead.

<!-- begin components: go run ./hack/components table -->

| Component | What for | Version we test | You may run | Kubernetes, by its makers |
|---|---|---|---|---|
| [Kubernetes](https://kubernetes.io/releases/) | everything | 1.36.4 | **1.35 to 1.36** |  |
| [NATS](https://www.synadia.com/legal/support) | the commit log, streams and key-value buckets | 2.15.3 | 2.15 | not stated |
| [PostgreSQL](https://www.postgresql.org/support/versioning/) | projections and Keycloak's accounts | 19.0 | 16 to 19; the tests run on 16 and 19 | not stated |
| [CloudNativePG](https://cloudnative-pg.io/docs/current/supported_releases) | runs Postgres | 1.31.0 | 1.31 | 1.35 to 1.37 |
| [Barman Cloud plugin](https://github.com/cloudnative-pg/plugin-barman-cloud/releases) | Postgres backups, if they are on | 0.16.0 | 0.16 | not stated |
| [cert-manager](https://cert-manager.io/docs/releases/) | certificates of the edge, NATS and webhooks | 1.21.4 | 1.21 | 1.33 to 1.36 |
| [Knative Serving](https://github.com/knative/community/blob/main/mechanics/RELEASE-SCHEDULE.md) | functions and agents | 1.24.2 | 1.24 | 1.35 or later |
| [Envoy Gateway](https://gateway.envoyproxy.io/news/releases/matrix/) | the edge, if it is on | 1.10.1 | 1.10 | 1.34 to 1.37 |
| [Keycloak](https://www.keycloak.org/downloads) | the identity provider that we ship | 26.8.4 | 26.8 | not stated |
| [Prometheus](https://prometheus.io/docs/introduction/release-cycle/) | metrics and alerts | 3.17.0 | 3.x | not stated |
| [Alertmanager](https://github.com/prometheus/alertmanager/releases) | sends the alerts, if it is on | 0.35.1 | 0.35 | not stated |
| [VictoriaLogs](https://github.com/VictoriaMetrics/VictoriaLogs/releases) | keeps log lines, if it is on | 1.57.0 | 1.x from 1.54 | not stated |
| [vmalert](https://github.com/VictoriaMetrics/VictoriaMetrics/releases) | alerts on log lines, if it is on | 1.159.0 | 1.x | not stated |
| [OpenTelemetry Collector](https://github.com/open-telemetry/opentelemetry-collector-releases/releases) | reads log lines on each node, and sends traces and metrics elsewhere, if they are on | 0.167.0 | 0.167 | not stated |
| [SeaweedFS](https://github.com/seaweedfs/seaweedfs/releases) | object storage of the examples; any S3 store will do | 4.58 | any S3 store that keeps `If-None-Match` | not stated |
| [policy-controller](https://github.com/sigstore/policy-controller/releases) | checks image signatures, if it is on | 0.13.1 | 0.13 | not stated |
| [Agent Sandbox](https://github.com/kubernetes-sigs/agent-sandbox/releases) | code that agents write, if it is on | 1.0.13 | 1.0 | not stated |
| [gVisor](https://gvisor.dev/docs/user_guide/install/) | the walls of a sandbox, if it is on | 20261214 | any; on GKE the node brings its own | not stated |
| [flagd](https://github.com/open-feature/flagd/releases) | evaluates flags | 0.19.0 | 0.19 | not stated |

<!-- end components -->

- **Kubernetes:** the releases that every component's makers support together. Another one may
  work; nobody has tried it. Our cluster tests run on the version in the second column.
- **You may run:** a minor release means any patch of it, and the newest patch is the best one.
  Another minor release may work, and we don't test it.
- **A component you don't use** doesn't count: without the edge, Envoy Gateway's range is not
  yours. A cloud's own service in place of one, such as a managed Postgres, has to be within
  the range too.

## How they are kept current

Every Monday [`components.yml`](../.github/workflows/components.yml) asks for each of them
whether

- its makers still support it, and for at least another 45 days,
- there is a newer patch release, and
- its images have a critical vulnerability that a newer version fixes.

What it finds is in one open issue, "Pinned components need a look", which the next run
brings up to date.

To raise a version, change it where it is pinned and in
[`deploy/components.yaml`](../deploy/components.yaml), then run
`go run ./hack/components table`. A test fails while they disagree. The pull request's cluster
<<<<<<< HEAD
tests install the new version. To raise one under an environment that is in use, follow
[Raise what Flyerbase stands on](upgrades.md).
=======
tests install the new version.
>>>>>>> origin/main

Two of them are also raised under an environment that is in use, in every run of the upgrade
test ([`hack/raise.sh`](../hack/raise.sh)): NATS from the minor release before ours, and
Postgres from the major version before ours. A program writes, reads and queries all the
while. The test fails if a write that was acknowledged isn't there afterwards, or if clients
get no answer for longer than 30 seconds. While Postgres is raised, its database is down, so
reads and queries may take up to 4 minutes then. The versions that it starts from are in
[`deploy/dev/versions.env`](../deploy/dev/versions.env).
