# deploy

Everything that installs Flyerbase onto a cluster.

- `kind/` local cluster config, kept in step with the `kind-cluster` module in
  [flyerbase-infra](https://github.com/ns-consult/flyerbase-infra).
- `dev/` pinned versions and Helm values for `make dev-up` ([guide](../docs/dev.md)).
- `crds/` and `functions/` the Function CRD, its controller, and the per-env dispatcher ([guide](../docs/functions.md)).
- `gateway/` the edge: Envoy Gateway routes and token checks ([guide](../docs/edge.md)).
- `argocd/` the app-of-apps that Argo CD syncs once `flyerbase-infra` has
  bootstrapped a cluster (issue #20).
- `charts/` Helm charts for Flyerbase services (issue #20).
