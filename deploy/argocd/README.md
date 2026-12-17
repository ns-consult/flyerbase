# argocd

The app-of-apps. `flyerbase-infra`'s `argocd-bootstrap` module points one root
Application at this folder; Argo CD then syncs every Application here.

| Application | Source | What it installs |
|---|---|---|
| `cert-manager` | jetstack Helm chart | Certificates for Knative (Let's Encrypt, HTTP-01) |
| `knative-serving` | [`deploy/knative-serving`](../knative-serving) | Knative Serving with Kourier, TLS for mapped domains ([ADR-0008](../../docs/adr/0008-functions-from-source.md)) |
| `nats` | NATS Helm chart | NATS with JetStream, three nodes ([ADR-0003](../../docs/adr/0003-nats-jetstream-backbone.md)) |
| `cloudnative-pg` | CloudNativePG Helm chart | The Postgres operator |
| `identity` | [`deploy/identity`](../identity) | Keycloak and the Auth API at id. and auth.flyer-base.com |
| `website` | [`deploy/website`](../website) | The project website as a Knative Service, mapped to flyer-base.com |

Sync waves order them: cert-manager, NATS and CloudNativePG (0), Knative (1),
identity and the website (2).

Versions match `deploy/dev/versions.env`, so the local cluster and GKE run the same
Knative and cert-manager.
