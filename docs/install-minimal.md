# Minimal install

The `flyerbase-env` chart's defaults are sized for production: two replicas
of six services, a two-instance Postgres, and object storage, the Config API
and the function dispatcher on. A small app that needs only documents,
sign-in and live updates doesn't need most of that. The **minimal profile**,
[`values-minimal.yaml`](../deploy/charts/flyerbase-env/values-minimal.yaml),
runs only the core:

| | Defaults | Minimal profile |
|---|---|---|
| Services | data, rules, realtime, storage, config, dispatcher | auth, data, rules, realtime |
| Pods | 12, plus 2 Postgres | 4, plus 1 Postgres |
| CPU requests | 700m | 100m |
| Memory requests | 896 Mi | 192 Mi |
| Needs in the cluster | NATS, CloudNativePG, an S3 bucket, Knative and the Function controller (for functions), the identity stack, the rollouts service | NATS and CloudNativePG |

The numbers are the chart's own requests, without Postgres. The defaults
stay as they are, so existing installs don't change on upgrade: the
profile is a file you pass with `-f`.

It is not highly available: one replica of everything and one Postgres
instance. For a laptop, a demo, a staging env or a small app, that is
usually fine. To try Flyerbase with nothing but Go, start with the
[quickstart](quickstart.md) instead.

## Install

You need a Kubernetes cluster with Helm, and two operators: NATS with
JetStream and CloudNativePG. With one NATS server, the profile's
`nats.replicas: 1` matches.

```sh
helm upgrade --install nats nats --repo https://nats-io.github.io/k8s/helm/charts/ \
  -n nats --create-namespace --set config.jetstream.enabled=true
helm upgrade --install cnpg cloudnative-pg --repo https://cloudnative-pg.github.io/charts \
  -n cnpg-system --create-namespace --wait
```

Then one project env. The Auth API runs in the release, so it needs a
signing key that survives restarts, and the rules engine needs your rules
([rules](rules.md)); the quickstart's rules are a start:

```sh
kubectl create namespace fb-demo-dev
openssl ecparam -name prime256v1 -genkey -noout -out key.pem
kubectl -n fb-demo-dev create secret generic auth-keys --from-file=key.pem
kubectl -n fb-demo-dev create configmap rules --from-file=examples/quickstart/rules

helm upgrade --install demo-dev deploy/charts/flyerbase-env -n fb-demo-dev \
  -f deploy/charts/flyerbase-env/values-minimal.yaml \
  --set auth.keysSecret=auth-keys --set rules.existingConfigMap=rules \
  --set data.types.notes=Note --wait
```

`flyerbase-data`, `flyerbase-auth` and `flyerbase-realtime` serve the [Data
API](data-api.md), the [Auth API](auth-api.md) and [realtime
listeners](realtime.md) on port 8080. Put them behind your ingress, or
`kubectl port-forward` them to try it. The Auth API's issuer defaults to its
in-cluster URL: set `auth.issuer` to its public URL once clients reach it
from outside, and sign-in providers in `auth.config`
([config](auth-api.md#config)).

## Turning things back on

Each component is one value away; see the [chart's
README](../deploy/charts/flyerbase-env/README.md) for all of them.

- Files: `storage.enabled=true` with `storage.bucket` and S3 credentials
  ([storage](storage.md)).
- Feature flags: `config.enabled=true` ([config](config.md)).
- Functions and triggers: `dispatcher.enabled=true`, with Knative and the
  Function controller installed ([functions](functions.md)).
- History and erasure: `archive.enabled=true` ([archive](archive.md)).
- High availability: raise `data.replicas`, `rules.replicas`,
  `realtime.replicas` and `postgres.instances` to 2 or more, and use
  `nats.replicas: 3` with a 3-server NATS.

## How it is tested

`make dev-up && make minimal` ([`hack/minimal.sh`](../hack/minimal.sh))
installs the profile on the kind dev cluster, checks that only those four
services run with one replica each, then signs in, writes, reads back and
sees the write on a listener. CI runs it after the upgrade test, and
`hack/check-chart.sh` checks what the profile renders on every chart change.
