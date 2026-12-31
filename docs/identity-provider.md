# The identity provider

Flyerbase's [Auth API](auth-api.md) gives out the tokens that everything checks. Who somebody
is, it learns from an identity provider: yours, if it speaks OpenID Connect, or a Keycloak
that you run next to it. This page installs that Keycloak
([why Keycloak](adr/0005-keycloak-behind-auth-api.md)). Guests need neither.

The chart `flyerbase-identity` brings two Keycloaks, their Postgres with a standby, a daily
copy of it, and a realm for each environment, which is kept as a file says. One release
serves all environments of a cluster.

## Install

The cluster needs [CloudNativePG](install-minimal.md). The passwords are yours to make, by hand as here
or with an operator that writes Secrets from your secret store:

```sh
kubectl create namespace identity
kubectl -n identity create secret generic keycloak-admin \
  --from-literal=username=admin --from-literal=password="$(openssl rand -base64 24)"
```

The realm is a file in the form that Keycloak exports. This one lets people sign in with
Google in a web app:

```json
{
  "realm": "acme-dev",
  "clients": [{
    "clientId": "acme-web", "publicClient": true, "redirectUris": ["https://app.example.com/*"],
    "attributes": {"pkce.code.challenge.method": "S256"}
  }],
  "identityProviders": [{
    "alias": "google", "providerId": "google", "enabled": true, "trustEmail": true,
    "config": {"clientId": "${GOOGLE_CLIENT_ID}", "clientSecret": "${GOOGLE_CLIENT_SECRET}"}
  }]
}
```

Its `${NAME}`s are the keys of Secrets that you name, here `acme-dev-google`:

```sh
helm upgrade --install identity oci://ghcr.io/ns-consult/charts/flyerbase-identity --version $VERSION \
  -n identity --set url=https://id.example.com \
  --set-file realms.acme-dev.file=realm.json --set 'realms.acme-dev.secrets={acme-dev-google}' \
  --wait --timeout 15m
```

**Let people reach it.** `route.parentRefs` names a Gateway that serves the host of `url`, and
makes a route to it. That route has the sign-in pages and not the admin console. With another
ingress, send `/realms/` and `/resources/` to the Service `keycloak`, port 8080, and have it set the
`X-Forwarded-*` headers itself, since Keycloak trusts them.

**Tell the environment's Auth API**, in `auth.config` of its chart:

```json
{"upstreams": [{"issuer": "https://id.example.com/realms/acme-dev", "audience": "acme-web", "kind": "user"}]}
```

For another environment, add its realm to `realms`. The two share the server and nothing
else: accounts, clients and signing keys are each realm's own.

## Change a realm

Change the file and run the same `helm upgrade`. A job makes the realm have what the file
says, and prints what it changed. Keycloak doesn't restart, and nobody is signed out:

```sh
kubectl -n identity logs job/keycloak-realm-acme-dev
# updated client acme-web: redirectUris
```

If the job fails, so does the upgrade, and the log has the reason.
[A realm as code](auth-api.md#a-realm-as-code) says what the file can have, and what stays as it is.

## When a pod goes

Who is signed in is in the database, and each sign-in that is going on is in the memory of
two pods. So one can go at any time: a person who has the sign-in form open sends it to the
other one and is in. With `replicas: 1` they have to start again. `zones.spread` puts the pods
and the database's two instances in different zones.

`make identity-drill` tries this in CI: it kills a pod between the form and the password.

## Backups

```sh
--set backup.enabled=true   # needs the Secret keycloak-backup
```

[The identity provider's database lost](operations.md#the-identity-providers-database-lost) says what the
Secret has, who may read the bucket, and how to restore. People keep their uid after it.

## Upgrade

[Keycloak](upgrades.md#keycloak) in the upgrade runbooks.

## Change its keys and passwords

- **A realm's signing key.** Make a new one with a higher priority. Keycloak signs with it at
  once and still publishes the old one, and the Auth API fetches a key that it doesn't
  know yet:

  ```sh
  kubectl -n identity exec -it deploy/keycloak -- bash
  cd /opt/keycloak/bin && export C="--config /tmp/kcadm"
  ./kcadm.sh config credentials $C --server http://localhost:8080 --realm master --user admin
  ./kcadm.sh create components $C -r acme-dev -s name=rsa-2027 -s providerId=rsa-generated \
    -s providerType=org.keycloak.keys.KeyProvider -s 'config.priority=["200"]' \
    -s 'config.enabled=["true"]' -s 'config.active=["true"]' -s 'config.keySize=["2048"]'
  ./kcadm.sh get components $C -r acme-dev -q type=org.keycloak.keys.KeyProvider --fields id,name
  ```

  Delete the old one with `./kcadm.sh delete components/ID` a day later. If a key
  was stolen, delete it at once: the Auth API refuses what is signed with it within 10 minutes.
- **The administrator's password.** Change it in Keycloak
  (`./kcadm.sh set-password $C -r master --username admin`) and in the Secret `keycloak-admin`.
  The job that applies the realms signs in with it.
- **A provider's secret**, such as Google's: change the Secret and run `helm upgrade`.
- **The database's password**: [upgrades](upgrades.md) has it for an environment's Postgres. Here the
  cluster is `keycloak-db`; restart Keycloak after it with
  `kubectl -n identity rollout restart deploy/keycloak`.

## What to watch

The pods have annotations for Prometheus to find their metrics, on port 9000:

| Metric | Look when |
|---|---|
| `vendor_cluster_size` | it is below `replicas` for minutes: the pods don't see each other, so a sign-in is lost with its pod. They talk on port 7800 |
| `http_server_requests_seconds_count{outcome="SERVER_ERROR",uri!~"/health.*"}` | it grows: the pod's log has the reason |
| `agroal_awaiting_count` | it isn't 0: requests wait for a connection to the database |
| `kube_cronjob_status_last_successful_time{cronjob="keycloak-backup"}` | it is over 26 hours ago |

The admin console is at `/admin/` of the same Service. It opens only where `url` leads to
this Keycloak, so the simplest is to route `/admin/` for yourself, behind a VPN or a list of
addresses. For single commands `kcadm.sh` in the pod is enough, as above.
