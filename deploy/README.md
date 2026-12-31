# deploy

Everything that installs Flyerbase onto a cluster.

- `kind/` local cluster config, kept in step with the `kind-cluster` module in
  [flyerbase-infra](https://github.com/ns-consult/flyerbase-infra).
- `dev/` pinned versions and Helm values for `make dev-up` ([guide](../docs/dev.md)).
- `crds/` and `functions/` the Function CRD, its controller, and the per-env dispatcher ([guide](../docs/functions.md)).
- `nats-tls/` certificates and values that make NATS take TLS connections only ([guide](../docs/encryption.md)).
- `gateway/` the edge: Envoy Gateway routes and token checks ([guide](../docs/edge.md)).
- `argocd/` the app-of-apps that Argo CD syncs once `flyerbase-infra` has
  bootstrapped a cluster (issue #20).
- `charts/flyerbase-env` the Helm chart for one project env: Data API, rules, storage, dispatcher, Postgres ([README](charts/flyerbase-env/README.md)).
- `charts/flyerbase-identity` the Helm chart for the identity provider: Keycloak, its database, backup and realms ([docs](../docs/identity-provider.md)).
- `demo/` the hosted flyer triage demo at demo.flyer-base.com ([README](demo/README.md)).
