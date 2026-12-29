# identity

Sign-in for the `demo` project's `dev` environment on GKE ([ADR-0005](../../docs/adr/0005-keycloak-behind-auth-api.md)):

| Host | Service | What |
|---|---|---|
| `id.flyer-base.com` | `keycloak` | Keycloak 26, realm `demo-dev`, Google as identity provider, public client `flyerbase-web` (PKCE) |
| `auth.flyer-base.com` | `auth-api` | The [Auth API](../../docs/auth-api.md): exchanges Keycloak ID tokens for Flyerbase tokens, anonymous sign-in |

Keycloak's database is a one-instance CloudNativePG cluster, `keycloak-db`. The
Auth API keeps users in the `FB_DEMO_DEV_AUTH` JetStream stream on the `nats`
cluster. The site's [demo page](https://flyer-base.com/demo/) drives both.

## Secrets

Created by hand, never committed:

```sh
# Keycloak's bootstrap admin
kubectl -n identity create secret generic keycloak-admin \
  --from-literal=username=admin --from-literal=password="$(openssl rand -base64 24)"

# The Google OAuth client (Google Auth Platform > Clients in the flyer-base project).
# Authorized redirect URI: https://id.flyer-base.com/realms/demo-dev/broker/google/endpoint
kubectl -n identity create secret generic keycloak-google \
  --from-literal=client-id=... --from-literal=client-secret=...

# Auth API signing keys: one P-256 key per file, named by date (docs/auth-api.md)
openssl ecparam -name prime256v1 -genkey -noout -out "$(date +%F).pem"
kubectl -n identity create secret generic auth-signing-keys --from-file="$(date +%F).pem"
```

## Backups

[`backup/`](backup/kustomization.yaml) copies Keycloak's database to an S3
bucket once a day. It isn't part of this directory's kustomization, because it
needs a bucket: [how to switch it on, and how to
restore](../../docs/operations.md#the-identity-providers-database-lost).

## Realm changes

`demo-dev-realm.json` is imported on Keycloak's first start only; Keycloak skips
realms that already exist, so settings added here later, such as the brute force
detection, aren't in a realm from before. Change a running realm in the admin console
(`https://id.flyer-base.com/admin/`), or delete the realm and restart to re-import.
