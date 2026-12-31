# argocd

The app-of-apps. `flyerbase-infra`'s `argocd-bootstrap` module points one root
Application at this folder; Argo CD then syncs every Application here.

| Application | Source | What it installs |
|---|---|---|
| `cert-manager` | jetstack Helm chart | Certificates for Knative (Let's Encrypt, HTTP-01) |
| `knative-serving` | [`deploy/knative-serving`](../knative-serving) | Knative Serving with Kourier, TLS for mapped domains ([ADR-0008](../../docs/adr/0008-functions-from-source.md)) |
| `nats` | NATS Helm chart | NATS with JetStream, three nodes ([ADR-0003](../../docs/adr/0003-nats-jetstream-backbone.md)) |
| `cloudnative-pg` | CloudNativePG Helm chart | The Postgres operator |
| `barman-cloud` | CloudNativePG `plugin-barman-cloud` chart | Postgres base backups and WAL to Cloud Storage for envs with `postgres.backup.enabled` ([erasure](../../docs/erasure.md#postgres-backups)) |
| `image-policy` | Sigstore policy-controller Helm chart and [`deploy/image-policy`](../image-policy) | Image signature checks, warn-only, in namespaces labelled `policy.sigstore.dev/include` ([docs](../../docs/supply-chain.md#checks-in-the-cluster)) |
| `prometheus` | [`deploy/observability/prometheus`](../observability/prometheus) | Prometheus for rollout checks, scraping pods that set `prometheus.io/scrape` |
| `agent-sandbox` | [`deploy/agent-sandbox`](../agent-sandbox) | The Agent Sandbox controller, which makes the shared problems checker's gVisor pods ([ADR-0012](../../docs/adr/0012-agent-sandbox.md)) |
| `identity` | [`deploy/identity`](../identity) | Keycloak and the Auth API at id. and auth.flyer-base.com |
| `rollouts` | [`deploy/rollouts`](../rollouts) | The rollouts service: release pointers, canaries and rollbacks ([ADR-0011](../../docs/adr/0011-rollout-engine.md)) |
| `functions` | [`deploy/functions`](../functions) | The Function CRD and controller ([docs](../../docs/functions.md)) |
| `demo` | [`deploy/demo`](../demo) | The hosted flyer triage demo at demo.flyer-base.com: a `flyerbase-env` release plus the demo's functions and host |
| `hosted` | [`deploy/hosted`](../hosted) | The hosted Flyerbase: the Environment controller, one Postgres server and the wildcard address of people's apps |
| `flyerbase-cloud` | `deploy/live` in ns-consult/flyerbase-cloud (private) | The dashboard where teams make those apps, at built.flyer-base.com |
| `nats-apps` | NATS Helm chart | The event logs of those apps, an account for each ([ADR-0022](../../docs/adr/0022-shared-cluster-isolation.md)) |
| `envs` (ApplicationSet) | [`deploy/envs`](../envs) | One `flyerbase-env` release per folder, in `fb-{project}-{env}` |
| `website` | [`deploy/website`](../website) | The project website as a Knative Service, mapped to flyer-base.com |
| `alertmanager`, `kube-state-metrics` (in [`alerting/`](alerting), not switched on) | [`deploy/observability`](../observability) | Alerts to a webhook or Slack, and alerts about pods that crash. Move the file up to turn them on ([sending alerts](../../docs/observability.md#sending-alerts)) |
| `otel-collector` (in [`collector/`](collector), not switched on) | [`deploy/observability/collector`](../observability/collector) | Sends traces and metrics to Google Cloud, Grafana Cloud or another service that takes OTLP. Make its Secret, then move the file up ([how](../../docs/observability.md#sending-traces-and-metrics-elsewhere)) |
| `logs` (in [`logs/`](logs), not switched on) | [`deploy/observability/logs`](../observability/logs) | Keeps what functions and services write after their pods are gone. Move the file up to turn it on; it takes a disk of 10 GiB and a small pod on each node ([function logs](../../docs/observability.md#function-logs)) |
| `envoy-gateway`, `edge` (in [`edge/`](edge), not switched on) | Envoy Gateway Helm chart, [`deploy/edge`](../edge) | HTTPS for environments on their own domains. Move the files up to turn it on; it adds a load balancer ([edge](../../docs/edge.md#install-the-edge)) |

Sync waves order them: cert-manager, NATS and CloudNativePG (0), Knative, Prometheus, the Barman Cloud plugin,
the image policy and Agent Sandbox (1),
identity, rollouts, functions and the website (2), the demo, the hosted apps and the envs (3),
their dashboard (4).

Versions match `deploy/dev/versions.env`, so the local cluster and GKE run the same
Knative and cert-manager.

A private repository needs a read-only deploy key of its own (a key works for one
repository). Made by hand, never committed:

```sh
ssh-keygen -t ed25519 -N "" -C argocd -f key
gh repo deploy-key add key.pub --repo ns-consult/flyerbase-cloud --title argocd
kubectl -n argocd create secret generic repo-flyerbase-cloud --from-literal=type=git \
  --from-literal=url=git@github.com:ns-consult/flyerbase-cloud.git --from-file=sshPrivateKey=key
kubectl -n argocd label secret repo-flyerbase-cloud argocd.argoproj.io/secret-type=repository
rm key key.pub
```
