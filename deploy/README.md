# deploy

Everything that installs Flyerbase onto a cluster.

- `kind/` local cluster config, kept in step with the `kind-cluster` module in
  [flyerbase-infra](https://github.com/ns-consult/flyerbase-infra).
- `argocd/` the app-of-apps that Argo CD syncs once `flyerbase-infra` has
  bootstrapped a cluster (issue #20).
- `charts/` Helm charts for Flyerbase services (issue #20).
