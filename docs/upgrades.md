# Raise what Flyerbase stands on, and change its credentials

[versions.md](versions.md) says which versions of NATS, Postgres and the others we test. This
page is how to raise them under an environment that is in use, what its clients see
meanwhile, and how to change the passwords and keys. To upgrade Flyerbase itself, read
[the changelog](../CHANGELOG.md) and run `helm upgrade` (or let Argo CD sync it).

Three things hold for all of them:

- **One at a time, and try it on a copy first.** Have a [backup](erasure.md#postgres-backups)
  and an [archive](archive.md) that are not older than a day.
- **With Argo CD**, change the version in `deploy/argocd` instead of running the `helm`
  command, and let it sync.
- **`--reset-then-reuse-values`** keeps the values that you gave at the install. With
  `--reuse-values`, Helm also keeps the old chart's own defaults, the old image among them:
  it says that the upgrade went well, and nothing has been raised.

## What clients see

Measured by the upgrade test ([`hack/raise.sh`](../hack/raise.sh)) on a local cluster with
three NATS servers, one copy of each service, one instance of Postgres and a small database.
A program writes, reads and queries ten times a second. Every write that was acknowledged was
there afterwards.

| What | Took | Writes: no answer | Reads and queries: no answer |
| --- | --- | --- | --- |
| NATS 2.14 to 2.15 | 105 s | 2.2 s | 0.1 s |
| Postgres 18 to 19 | 50 s | 0.1 s | 50 s |
| A new database password | 14 s | 0.2 s | 0.3 s |

"No answer" is the longest time in which none of its requests worked. A client
that sends a write again should give it [an idempotency key](data-api.md), since the first
one may have been stored.

## NATS

A minor release at a time, such as 2.14 to 2.15. Read its
[upgrade guide](https://docs.nats.io/release-notes/) first: it says which data an older
server can no longer read, which is what decides if there is a way back.

1. Every stream has all of its copies:

   ```sh
   kubectl -n nats exec deploy/nats-box -- nats stream report
   ```

   No replica may be marked with `!` or as outdated. With one server or one copy of a stream
   there is no roll: writes stop until the server is back.
2. Raise the chart:

   ```sh
   helm upgrade nats nats --repo https://nats-io.github.io/k8s/helm/charts/ \
     --version {version} -n nats --reset-then-reuse-values --wait --timeout 10m
   ```

   The servers restart one after the other. Each hands its streams to another server and
   closes its connections first, and the next one waits until it has caught up.
3. `nats stream report` again, and see that `FlyerbaseStreamCopyMissing` and
   `FlyerbaseStreamWithoutLeader` ([alerts](observability.md#alerts)) stay quiet.

A server that doesn't come back: [a lost node](operations.md#a-lost-node). All of them:
[NATS servers are down](operations.md#nats-servers-are-down).

## The Postgres operator

Read the [release notes](https://cloudnative-pg.io/docs/current/release_notes/) of each
minor release between yours and the new one, and take them one after the other.

```sh
helm upgrade cnpg cloudnative-pg --repo https://cloudnative-pg.github.io/charts \
  --version {chart version} -n cnpg-system --reset-then-reuse-values --wait
```

The new operator then restarts **every database that it runs**, Keycloak's too, one instance
at a time. With two instances the second one takes over, which clients see as a query that
fails. With one, reads and queries fail until it is back, and writes go on. If the Barman
Cloud plugin is installed, raise it afterwards, in the same way.

## Postgres

A database stays on the image it was made with, also when the operator's own default gets
newer. Name the new one in the environment's values:

```yaml
postgres:
  imageName: ghcr.io/cloudnative-pg/postgresql:19.0-minimal-trixie
```

Environments with [vector search](agents.md) need a `standard` image. Take one with the same
name of the operating system as now (`trixie`, `bookworm`): the operator refuses another one
for a new major version, and a patch on another one can change how texts are sorted.

**A patch** (18.6 to 18.7) replaces one instance after the other, as above.

**A major version** (18 to 19) stops the database, runs `pg_upgrade` and starts it again. All
instances are down for that time. Reads, queries and rules that look at other documents get a
503 with `Retry-After`. Writes go on, since they go to the log.

1. With `postgres.backup.enabled`, take a base backup, and give the backups after it a folder
   of their own in the same change. A backup can't be restored across the two versions:

   ```yaml
   postgres:
     imageName: ghcr.io/cloudnative-pg/postgresql:19.0-minimal-trixie
     backup:
       serverName: acme-prod-pg-19
   ```

2. Sync or `helm upgrade`. `kubectl -n fb-{project}-{env} get jobs,cluster` shows the job
   `{pod}-major-upgrade`, and its log what it does.
3. Once the cluster is ready, let Postgres count its tables again, or queries can be slow for
   a while: `kubectl cnpg psql {release}-pg -n fb-{project}-{env} -- flyerbase -c ANALYZE`.
4. Take a base backup.

**If it fails**, put the old image back. `pg_upgrade` hasn't changed the old files then. If
the new version has started and is no good, there is no way back, and none is needed: the
database is a copy of the log. Make it again with the old image, as in
[Postgres lost](operations.md#postgres-lost).

## Knative Serving

One minor release at a time, with Kourier of the same one. Read the
[release notes](https://github.com/knative/serving/releases) for steps of their own.

```sh
kubectl apply --server-side --force-conflicts -f https://github.com/knative/serving/releases/download/{version}/serving-crds.yaml
kubectl apply --server-side --force-conflicts -f https://github.com/knative/serving/releases/download/{version}/serving-core.yaml
kubectl apply --server-side --force-conflicts -f https://github.com/knative-extensions/net-kourier/releases/download/{version}/kourier.yaml
```

With Argo CD, change both versions in `deploy/knative-serving/kustomization.yaml`. Look at a
Function afterwards: `kubectl get functions -A` has them all ready, and one that is at zero
answers. Events and tasks that a function doesn't get while Knative restarts are sent again
([retries](functions.md)). A person's call to a public function can fail then. We don't
measure this.

## The gateway

Envoy Gateway's chart brings its types and those of the Gateway API, but Helm doesn't
change types that are there. They go first:

```sh
helm pull oci://docker.io/envoyproxy/gateway-helm --version {version} --untar
kubectl apply --server-side --force-conflicts -f gateway-helm/charts/crds/crds/ -R
helm upgrade eg oci://docker.io/envoyproxy/gateway-helm --version {version} \
  -n envoy-gateway-system --reset-then-reuse-values --wait
```

Argo CD applies the types by itself. The new release brings a newer Envoy, so its pods are
replaced, the new ones before the old ones go. Requests go on. Listeners are cut off when an
old pod ends, and connect again by themselves. Read the
[release notes](https://gateway.envoyproxy.io/news/releases/) for what has changed in routes
and policies, and try it with [`hack/check-edge.sh`](../hack/check-edge.sh), which translates
all of ours with the version in `deploy/dev/versions.env`.

## Keycloak

People who are signed in notice nothing: the Auth API gives them new tokens without asking
Keycloak. Only a sign-in needs it.

1. [Back its database up](operations.md#the-identity-providers-database-lost). A new minor
   release changes the tables at its first start, and the old one can't go on with them.
2. Read the [upgrading guide](https://www.keycloak.org/docs/latest/upgrading/) for what your
   themes, extensions and clients need.
3. With [the chart](identity-provider.md), upgrade to the version of the chart that names the
   new image, or set `image`. A patch release, such as 26.8.4 after 26.8.3, takes the pods one
   after the other. For a new minor release add `--set strategy=Recreate`: the two versions
   can't work side by side, so nobody can sign in for about a minute.
   With `deploy/identity`, change the image in `keycloak.yaml` and apply it. Knative starts the
   new pod, and sends sign-ins to it once it is ready. Who is in the middle of a sign-in then
   may have to start again.
4. Sign in, from a private window. If that doesn't work, put the old image and the backup
   back.

## cert-manager

Certificates that are there go on working while it is away.

```sh
kubectl apply --server-side --force-conflicts -f https://github.com/cert-manager/cert-manager/releases/download/{version}/cert-manager.yaml
```

Then `kubectl get certificates -A` has them all ready.

## Change the credentials

Services read passwords and keys when they start. So the order is always: make the new one
work beside the old one, restart the services, then take the old one away.

### NATS

On a cluster shared by projects, each environment has [a key of its
own](projects.md#change-an-environments-nats-key), and the old one works for an hour beside
the new one. A NATS without accounts has no credentials: only the network keeps others out.

### The database

CloudNativePG makes a new password when the Secret is deleted. Restart the services right
after it, since Postgres takes only one:

```sh
kubectl -n fb-shop-prod delete secret {release}-pg-app
until kubectl -n fb-shop-prod get secret {release}-pg-app; do sleep 1; done
kubectl -n fb-shop-prod rollout restart deploy
```

Connections that are open stay open, so the old pods go on until the new ones are ready.

In the upgrade test no request failed.

For a database of your own (`postgres.existingSecret`), make a second role that may do what
the first one may, put it in the Secret, restart, and drop the first one. The tables have to
belong to a role that both are members of.

Keycloak's is the same with `keycloak-db-app` in its namespace. Knative restarts it when its
revision changes, such as by an annotation in `deploy/identity/keycloak.yaml`.

### The object store

1. Make a second key for the same account at the provider.
2. Put it in the Secret that `storage.s3.credentialsSecret` names, and in
   `postgres.backup.credentialsSecret` if that is another one.
3. `kubectl -n fb-shop-prod rollout restart deploy`.
4. Delete the old key after an hour: links for uploads and downloads that were signed with it
   work until they expire, and stop at once when it goes.

### Signing keys of the Auth API

Two work side by side: [tokens](auth-api.md#tokens).

### Certificates

cert-manager replaces them by itself, and nothing has to restart: NATS
([encryption](encryption.md#certificates-change-by-themselves)), the edge, Knative's domains.
CloudNativePG replaces the database's. For a new one now, `cmctl renew -n {namespace} {name}`.
To replace a CA, everybody has to trust both for a while:
[NATS](encryption.md#certificates-change-by-themselves), [your own](encryption.md#a-ca-of-your-own).
