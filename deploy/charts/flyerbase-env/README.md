# flyerbase-env

Helm chart for one Flyerbase project environment, such as `demo/dev`. Install
one release per project env, into namespace `fb-{project}-{env}`.

| Component | What it runs | Toggle |
|---|---|---|
| `flyerbase-data` | The [Data API](../../../docs/data-api.md) and its Postgres projection | always |
| `flyerbase-realtime` | The [realtime gateway](../../../docs/realtime.md): SSE and WebSocket listeners, optional HPA | `realtime.enabled` |
| `flyerbase-archiver` | One `flyerbase-data -archive` pod that copies the commit log to object storage as [Parquet](../../../docs/archive.md), with `archive.iceberg.enabled` registers it as an Iceberg table, and with `archive.compaction.enabled` [compacts](../../../docs/archive.md#compaction) the stream to each document's latest event below what is archived, and with `archive.erasure.enabled` runs the [erasure worker](../../../docs/erasure.md) | `archive.enabled` |
| `flyerbase-rules` | The [rules engine](../../../docs/rules.md), with policies from a ConfigMap | always |
| `flyerbase-storage` | The [Storage API](../../../docs/storage.md) over an S3 API (Cloud Storage, SeaweedFS) | `storage.enabled` |
| `flyerbase-config` | The [Config API](../../../docs/config.md): flagd with the published flag sets (`config.sets`), and OFREP with targeting from the verified token | `config.enabled` |
| `flyerbase-hosting` | [Hosting](../../../docs/hosting.md): static sites by host (`hosting.hosts`) and preview channels (`hosting.previewDomain`) | `hosting.enabled` |
| `flyerbase-messaging` | [Messaging](../../../docs/messaging.md): devices, topics and push delivery over Web Push (`messaging.webPush`), FCM (`messaging.fcm`) and APNs (`messaging.apns`) | `messaging.enabled` |
| `flyerbase-dispatcher` | The [trigger dispatcher](../../../docs/functions.md) for this env's functions | `dispatcher.enabled` |
| `flyerbase-auth` | The [Auth API](../../../docs/auth-api.md), for tests and small installs | `auth.deploy` |
| `flyerbase-hibernate` | Hibernates the projection database of an idle env and wakes it on demand ([#184](https://github.com/ns-consult/flyerbase/issues/184)) | `postgres.hibernate.enabled` |
| `flyerbase-tools` | [Tool proxy](../../../docs/agents.md#mcp-tools): agents reach MCP servers (`tools.servers`) through it, with a rules decision per call, and serves the platform data tools over MCP at `/mcp`; agent pods get an in-cluster-only egress policy | `tools.enabled` |
| `flyerbase-sandbox` | The [code sandbox](../../../docs/adr/0012-agent-sandbox.md): the `run_code` MCP tool, reached only through the tool proxy; each run claims a fresh Agent Sandbox pod (`sandbox.runtimeClassName`, gVisor by default) from a warm pool, with no network and no token. Needs the Agent Sandbox controller | `sandbox.enabled` |
| `flyerbase-checker` | The [platform checker](../../../docs/problems.md#the-platforms-checker) for shared problems: a verdict for each hand-in of `checker.problems`, checked in fresh Agent Sandbox pods of the checker image (`checker.runtimeClassName`, gVisor by default) with no network and no token. No warm pool unless `checker.warmPool` says. Needs the Agent Sandbox controller and the `checker` role in the Auth API's config | `checker.enabled` |
| `flyerbase-lock-assistant` | The [lock assistant](../../../docs/problems.md#the-platforms-lock-assistant) for shared problems: a model attacks the tests of the specs of `lockAssistant.tasks` before a person locks them, within `lockAssistant.specTokens` a spec and `lockAssistant.tokens` in all. Runs the checker image and tries its fakes in the checker's pods. Needs the checker, the desk, the model gateway and an agent in the Auth API's config | `lockAssistant.enabled` |
| `flyerbase-desk` | The [desk](../../../docs/problems.md#the-desk) for shared problems: tasks and leases over MCP at `/mcp`, and the problem page, lock queue and join page. Reads and writes through the Data API as the `desk` role, which needs the problems contracts loaded and the role in the Auth API's config. No ingress: route what to publish to its Service, never `/metrics` | `desk.enabled` |
| `flyerbase-vectors` | The vector index of [semantic memory](../../../docs/agents.md#semantic-memory): `flyerbase-data -vectors -index-vectors` in one pod, embedding through the model gateway; `flyerbase-data` then serves `POST /v1/search` | `vectors.enabled` |
| `flyerbase-console` | The read-only [console](../../../docs/console.md): swarms of agents (board, budget, sessions, live activity) and service health, reached by port forward | `console.enabled` |
| `flyerbase-firestore` | The [Firestore-compatible endpoint](../../../docs/firestore-api.md) for unchanged Firebase SDKs: gRPC on 8091, REST and WebChannel on 8092. One replica until #324 | `firestore.enabled` |
| Postgres | A CloudNativePG `Cluster` for the projection | `postgres.create` |
| RoleBinding | Lets the [rollouts service](../../../docs/rollouts.md) shift traffic between function revisions | `rollouts.bindRole` |
| RoleBinding | Lets it move the weights of the namespace's HTTPRoutes, for [a function in two places](../../../docs/rollouts.md#functions-in-two-places) | `rollouts.bindRoutes`, off |

For a small install, [`values-minimal.yaml`](values-minimal.yaml) runs only
the core: data (serving realtime listeners too, `realtime.embedded`), rules
and the Auth API, one replica each, with every optional component off ([minimal install](../../../docs/install-minimal.md)).

For an environment that goes on when a zone is lost, [`values-zones.yaml`](values-zones.yaml)
keeps the copies of each service and of Postgres in different zones ([a lost
zone](../../../docs/operations.md#a-lost-zone)).

Cluster-wide pieces are installed once, outside this chart, by the Argo CD
app of apps in [`deploy/argocd`](../../argocd): NATS, CloudNativePG, Knative
Serving, the identity stack, the rollouts service, and the Function
controller ([`deploy/functions`](../../functions)).

## Install

```sh
kubectl create namespace fb-demo-dev
kubectl label namespace fb-demo-dev flyerbase.dev/project=demo flyerbase.dev/env=dev
kubectl -n fb-demo-dev create secret generic flyerbase-storage-s3 \
  --from-literal=S3_ACCESS_KEY_ID=... --from-literal=S3_SECRET_ACCESS_KEY=...
helm install demo-dev deploy/charts/flyerbase-env -n fb-demo-dev \
  --set storage.bucket=flyers \
  --set data.types.events=Event --set data.types.approvals=Approval \
  --set data.approvals=approvals \
  --set-file 'rules.files.schema\.cedarschema=examples/flyer-triage/rules/schema.cedarschema' \
  --set-file 'rules.files.01-users\.cedar=examples/flyer-triage/rules/01-users.cedar'
```

Rules can also come from a ConfigMap you manage (`rules.existingConfigMap`),
which is easier for a directory of policies:

```sh
kubectl -n fb-demo-dev create configmap demo-rules --from-file=examples/flyer-triage/rules
```

`data.indexesConfigMap` is the same for the composite indexes. With both,
[`flyerbase deploy`](../../../docs/deploy.md) can change them without Helm.

The namespace labels tell the Function controller which project env a
Function belongs to. See [`values.yaml`](values.yaml) for every setting.

## Images

Images come from `images.repository`, one per service (`flyerbase-data`,
`flyerbase-rules`, ...), at `images.tag`. Pin a service with
`images.digests.<service>: sha256:...`. The
[images workflow](../../../.github/workflows/images.yml) builds them with
Cloud Native Buildpacks.

## Tests

`hack/check-chart.sh` lints the chart and validates what it renders with
kubeconform. `make dev-up && make e2e` installs it on the local kind cluster
and checks the walking skeleton end to end: an anonymous sign-in, a write and
read through the Data API, a function's trigger firing, and a trace in
Jaeger. The [e2e workflow](../../../.github/workflows/e2e.yml) runs the same on
every push to `main`.
