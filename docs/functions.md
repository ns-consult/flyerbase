# Functions

A function is an HTTP service that receives events as CloudEvents. It runs on
Knative Serving; the Flyerbase dispatcher delivers events to it
([ADR-0006](adr/0006-trigger-dispatcher.md)). Functions can be written in any
language, and from source they are built with Cloud Native Buildpacks
([ADR-0008](adr/0008-functions-from-source.md)).

A `Function` resource declares the function and its trigger. The controller
([`internal/functions`](../internal/functions),
[`cmd/flyerbase-functions`](../cmd/flyerbase-functions)) runs it as a Knative
Service and hands its trigger to the dispatcher
([`internal/dispatch`](../internal/dispatch),
[`cmd/flyerbase-dispatcher`](../cmd/flyerbase-dispatcher)).

## The Function resource

```yaml
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: publisher
  namespace: fb-demo-dev        # labelled flyerbase.dev/project=demo, flyerbase.dev/env=dev
spec:
  image: ghcr.io/acme/publisher@sha256:...   # or source: {git, revision, path}, issue #56
  env:
    - name: SITE
      value: flyer-base.com
  scaling:
    minScale: 0
    maxScale: 10
    concurrency: 10
  trigger:
    document:                   # or storage: {bucket: uploads, prefix: users}
      path: events/{id}
      events: [created, updated]    # empty means every write
  delivery:
    timeout: 15s
    ordered: false
```

The controller:

1. reads the project and env from the namespace's `flyerbase.dev/project` and
   `flyerbase.dev/env` labels;
2. server-side applies a Knative Service of the same name, owned by the
   Function, with `networking.knative.dev/visibility: cluster-local` (event
   functions are reached by the dispatcher, not the internet), the scaling
   annotations, and `FLYERBASE_PROJECT`, `FLYERBASE_ENV` and
   `FLYERBASE_FUNCTION` in the environment, and a service account token
   projected with audience `flyerbase-auth` at the path in
   `FLYERBASE_SA_TOKEN_FILE`, which the function exchanges at the Auth API
   for its workload token;
3. compiles the trigger into `status.trigger` (stream, subject filter, event
   types). A document trigger reads the database's commit log; a storage
   trigger reads `FB_{P}_{E}_STORAGE` for `object.v1.finalized` under the
   prefix;
4. once Knative reports the Service ready, sets `Ready` and adds the trigger,
   named `fn-{name}`, to the namespace's `flyerbase-triggers` ConfigMap, which
   the namespace's dispatcher mounts. Deleting the Function removes it.
   The kubelet takes up to a minute or so to refresh that file, so the
   trigger carries `status.trigger.since`, the time it was first compiled,
   and the dispatcher's new consumer starts there: writes made in between
   are delivered, not lost.

`kubectl get fn` shows readiness, the compiled filter and the URL. Reasons
for `Ready=False` include `NoProject`, `SourceNotSupported` (until #56),
`InvalidTrigger`, `ServiceFailed`, and Knative's own reasons while the
revision rolls out. The API server rejects a Function with both `image` and
`source`, or two triggers.

Manifests: [`deploy/crds`](../deploy/crds) and
[`deploy/functions`](../deploy/functions) (controller and RBAC, cluster-wide),
and [`deploy/functions/env`](../deploy/functions/env) (the dispatcher, one
per project env, reading release pointers from `FB_{P}_{E}_ROLLOUTS` for
canary splits, plus the RoleBinding that lets the
[rollouts service](rollouts.md) shift traffic between function revisions). `make generate` regenerates the CRD, deepcopy code and RBAC
from the Go types; CI fails if they are stale. Controller tests run against a
real API server: `export KUBEBUILDER_ASSETS=$(make -s envtest)`.

Templates for Go, Python and TypeScript are in
[`templates/functions`](../templates/functions).

## Request

`POST /`, CloudEvents 1.0 over HTTP in binary mode:

- every attribute and extension is a `ce-` header: `ce-id`, `ce-type`,
  `ce-source`, `ce-subject`, `ce-time`, and the Flyerbase extensions such as
  `ce-authtype`, `ce-authid`, `ce-correlationid`, `ce-causationid`, `ce-hops`,
  `ce-sequence`, `ce-rulesetrevision`, `ce-onbehalfof`;
- `Content-Type` is the event's `datacontenttype`, and the body is its `data`;
- `traceparent` continues the trace of the write that caused the event;
- `Flyerbase-Delivery-Attempt` (from 1), `Flyerbase-Stream-Sequence` and
  `Flyerbase-Trigger` describe the delivery.

Delivery is at least once. A function must be idempotent on `ce-id`.

## Response

| Response | Result |
|---|---|
| 2xx | Done |
| 5xx, 408, 429, timeout, connection error | Retried with backoff (1 s, 5 s, 30 s by default), honoring `Retry-After` up to 5 minutes |
| Any other 4xx | Dead-lettered at once |

The response body is ignored. A function writes back through the Data API
with its own identity, so every write it makes is authorized and logged, and
carries the event it reacted to as its cause.

## Dead letters

An event is dead-lettered when the function rejects it, when retries run out
(5 attempts by default), when it cannot be parsed, or when its chain is
already `event.MaxHops` (16) deep, because anything the function wrote in
response would be over the limit. Dead letters go to the stream
`FB_{P}_{E}_DLQ` on `fb.{project}.{env}.dlq.{trigger}`, kept 14 days, with
headers `Flyerbase-Reason` (`rejected`, `retries-exhausted`, `unparseable`,
`too-many-hops`), `Flyerbase-Status`, `Flyerbase-Attempts`,
`Flyerbase-Source-Stream` and `Flyerbase-Source-Sequence`, so each one can be
inspected and redriven.

## Triggers

Each trigger is a durable JetStream consumer on the commit log (or another
event stream) whose subject filter is the compiled path pattern, so NATS does
the matching: `posts/{id}` becomes `fb.{p}.{e}.db.{d}.doc.posts.*` and never
sees `posts/p1/comments/c1`. A trigger can also list event types.

| Setting | Default | |
|---|---|---|
| `maxDeliver` | 5 | attempts before dead-lettering |
| `backoff` | 1s, 5s, 30s | delay before retry n; the last repeats |
| `timeout` | 30s | per attempt |
| `concurrency` | 20 | in flight per dispatcher replica |
| `maxAckPending` | `concurrency` | in flight across all replicas: the function's total budget |
| `ordered` | false | one event at a time, in log order, retries included |

`flyerbase-dispatcher -config triggers.json` reads triggers from a file and
reloads it when it changes. The controller writes that file through the
ConfigMap; it can also be written by hand:

```json
{"triggers": [{"name": "publish-events", "stream": "FB_DEMO_DEV_DB_DEFAULT",
  "filter": "fb.demo.dev.db.default.doc.events.*",
  "types": ["dev.flyerbase.document.v1.updated"],
  "url": "http://publisher.fb-demo-dev.svc.cluster.local", "timeout": "15s"}]}
```

Changing a trigger keeps its consumer's position; removing it deletes the
consumer.

## Metrics

`flyerbase.dispatch.deliveries` and `flyerbase.dispatch.latency` by trigger
and outcome, and `flyerbase.dispatch.dead_letters` by trigger and reason, on
`/metrics`. Each delivery is a span named `dispatch.deliver`, a child of the
writer's span.
