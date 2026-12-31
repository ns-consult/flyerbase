# Minimal install

The `flyerbase-env` chart's defaults are sized for production: two replicas
of six services, a two-instance Postgres, and object storage, the Config API
and the function dispatcher on. A small app that needs only documents,
sign-in and live updates doesn't need most of that. The **minimal profile**,
[`values-minimal.yaml`](../deploy/charts/flyerbase-env/values-minimal.yaml),
runs only the core:

| | Defaults | Minimal profile |
|---|---|---|
| Services | data, rules, realtime, storage, config, dispatcher | auth, data (with realtime), rules |
| Pods | 12, plus 2 Postgres | 3, plus 1 Postgres |
| CPU requests | 700m | 75m |
| Memory requests | 896 Mi | 144 Mi |
| Needs in the cluster | NATS, CloudNativePG, an S3 bucket, Knative and the Function controller (for functions), the identity stack, the rollouts service | NATS and CloudNativePG |

The numbers are the chart's own requests, without Postgres. The defaults
stay as they are, so existing installs don't change on upgrade: the
profile is a file you pass with `-f`.

It is not highly available: one replica of everything and one Postgres
instance. For a laptop, a demo, a staging env or a small app, that is
usually fine. One NATS server also takes only
[about 400 transactions a second](scaling.md#transactions-need-three-nats-servers). To try Flyerbase with nothing but Go, start with the
[quickstart](quickstart.md) instead.

## Install

You need a Kubernetes cluster with Helm, and two operators: NATS with
JetStream and CloudNativePG. With one NATS server, the profile's
`nats.replicas: 1` matches.

```sh
helm upgrade --install nats nats --repo https://nats-io.github.io/k8s/helm/charts/ \
  -n nats --create-namespace --set config.jetstream.enabled=true \
  --set config.merge.max_payload=8388608 # documents up to 1 MiB, see data-api.md
helm upgrade --install cnpg cloudnative-pg --repo https://cloudnative-pg.github.io/charts \
  -n cnpg-system --create-namespace --wait
```

### Pick a release

A [release](https://github.com/ns-consult/flyerbase/releases) has everything in one
version: images for amd64 and arm64 that anyone can pull, the chart, and the
`flyerbase` command for Linux and macOS.

```sh
VERSION=0.1.0
helm show values oci://ghcr.io/ns-consult/charts/flyerbase-env --version $VERSION
```

The chart's defaults name the images of its own version. To mirror them, copy them to
your registry under the same names and tags, and set `images.repository`. [Check the
signatures](supply-chain.md#verify-an-image) of what you mirror.

If the releases page is still empty, or you run a commit of `main`, [build the
images](#build-the-images-yourself) first.

### Install an env

Then one project env. The Auth API runs in the release, so it needs a
signing key that survives restarts, and the rules engine needs your rules
([rules](rules.md)); the quickstart's rules are a start:

```sh
kubectl create namespace fb-demo-dev
openssl ecparam -name prime256v1 -genkey -noout -out key.pem
kubectl -n fb-demo-dev create secret generic auth-keys --from-file=key.pem
kubectl -n fb-demo-dev create configmap rules --from-file=examples/quickstart/rules

helm pull oci://ghcr.io/ns-consult/charts/flyerbase-env --version $VERSION --untar
helm upgrade --install demo-dev oci://ghcr.io/ns-consult/charts/flyerbase-env \
  --version $VERSION -n fb-demo-dev -f flyerbase-env/values-minimal.yaml \
  --set auth.keysSecret=auth-keys --set rules.existingConfigMap=rules \
  --set data.types.notes=Note --wait
```

`flyerbase-data`, `flyerbase-auth` and `flyerbase-realtime` serve the [Data
API](data-api.md), the [Auth API](auth-api.md) and [realtime
listeners](realtime.md) on port 8080. In this profile the data pod serves the
listeners too (`realtime.embedded`, which runs `flyerbase-data -realtime`), and
the `flyerbase-realtime` Service points at it, so routes keep working. Open
listeners then use the data pod's memory: about 8 KB each plus the shared
event buffer (`realtime.buffer`). Put them behind your ingress, or
`kubectl port-forward` them to try it. The Auth API's issuer defaults to its
in-cluster URL: set `auth.issuer` to its public URL once clients reach it
from outside, and sign-in providers in `auth.config`
([config](auth-api.md#config)).

## Build the images yourself

Build the three services this profile runs from a checkout, and push them to a
registry your cluster can pull from:

```sh
REGISTRY=registry.example.com/flyerbase
mkdir -p build
for svc in flyerbase-auth flyerbase-data flyerbase-rules; do
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o build/$svc ./cmd/$svc
  docker build --platform linux/amd64 --build-arg CMD=$svc -t $REGISTRY/$svc:main \
    -f hack/e2e/Dockerfile build
  docker push $REGISTRY/$svc:main
done
```

Use `arm64` if your nodes do. Other components need their own image, built the
same way from `cmd/`.

Then install the chart from the checkout, `deploy/charts/flyerbase-env` in place of the
`oci://` address and `--version`, with `--set images.repository=$REGISTRY`.

## Turning things back on

Each component is one value away; see the [chart's
README](../deploy/charts/flyerbase-env/README.md) for all of them.

- Files: `storage.enabled=true` with `storage.bucket` and S3 credentials
  ([storage](storage.md)).
- Feature flags: `config.enabled=true` ([config](config.md)).
- Functions and triggers: `dispatcher.enabled=true`, with Knative and the
  Function controller installed ([functions](functions.md)).
- History and erasure: `archive.enabled=true` ([archive](archive.md)).
- Listeners in their own pods, to scale them apart from the Data API:
  `realtime.embedded=false` ([scaling](realtime.md#scaling)).
- High availability: raise `data.replicas`, `rules.replicas` and
  `postgres.instances` to 2 or more (and `realtime.replicas` when listeners
  are not embedded), and use `nats.replicas: 3` with a 3-server NATS.

## How it is tested

`make dev-up && make minimal` ([`hack/minimal.sh`](../hack/minimal.sh))
installs the profile on the kind dev cluster, checks that only those three
services run with one replica each, then signs in, writes, reads back and
sees the write on a listener. CI runs it after the upgrade test, and
`hack/check-chart.sh` checks what the profile renders on every chart change.
