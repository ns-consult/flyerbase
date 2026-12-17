# argocd

The app-of-apps. `flyerbase-infra`'s `argocd-bootstrap` module points one root
Application at this folder; Argo CD then syncs every Application here.

| Application | Source | What it installs |
|---|---|---|
| `cert-manager` | jetstack Helm chart | Certificates for Knative (Let's Encrypt, HTTP-01) |
| `knative-serving` | [`deploy/knative-serving`](../knative-serving) | Knative Serving with Kourier, TLS for mapped domains ([ADR-0008](../../docs/adr/0008-functions-from-source.md)) |
| `website` | [`deploy/website`](../website) | The project website as a Knative Service, mapped to flyer-base.com |

Sync waves order them: cert-manager (0), Knative (1), the website (2).

Versions match `deploy/dev/versions.env`, so the local cluster and GKE run the same
Knative and cert-manager.
