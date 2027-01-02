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
  image: ghcr.io/acme/publisher@sha256:...   # or source:, see "From source"
  env:
    - name: SITE
      value: flyer-base.com
  args: ["-verbose"]            # passed to the image's entrypoint
  serviceAccountName: publisher # the identity it gets workload tokens for
  # cloudIdentity: true         # and the cloud's credentials for it, see "A cloud identity"
  resources:                    # per instance, see "Memory and CPU"
    requests: {memory: 256Mi, cpu: 100m}
    limits: {memory: 1Gi}
  timeout: 2m                   # per request or event, see "Timeouts"
  # http: {public: true}        # instead of a trigger, see "Public functions"
  scaling:
    minScale: 0
    maxScale: 10
    concurrency: 10
  trigger:
    document:                   # or storage: {bucket: uploads, prefix: users, events: [deleted]}, schedule: {cron: "@daily"}, task: {}, config: {set: web}, topic: {name: user-signed-up}, job: {name: export}, or user: {events: [created]}
      path: events/{id}
      events: [created, updated]    # empty means every write
      fields: [status, address.city]    # only if one of these changes; empty means any
  delivery:
    ordered: false
    rateLimit: 30/m             # per dispatcher replica; also 5/s or 100/h
```

The controller:

1. reads the project and env from the namespace's `flyerbase.dev/project` and
   `flyerbase.dev/env` labels;
2. server-side applies a Knative Service of the same name, owned by the
   Function, with `networking.knative.dev/visibility: cluster-local` (event
   functions are reached by the dispatcher, not the internet, and
   [public ones](#public-functions) only through the edge), the scaling
   annotations, `args`, and `FLYERBASE_PROJECT`, `FLYERBASE_ENV` and
   `FLYERBASE_FUNCTION` in the environment (a Function's own `env` can't
   override these or `FLYERBASE_SA_TOKEN_FILE`), and a service account token
   projected with audience `flyerbase-auth` at the path in
   `FLYERBASE_SA_TOKEN_FILE`, which the function exchanges at the Auth API
   for its workload token;
3. compiles the trigger into `status.trigger` (stream, subject filter, event
   types). A document trigger reads the database's commit log; a storage
   trigger reads `FB_{P}_{E}_STORAGE` for the [events it names](#files) under
   the prefix;
4. once Knative reports the Service ready, sets `Ready` and adds the trigger,
   named `fn-{name}`, to the namespace's `flyerbase-triggers` ConfigMap, which
   the namespace's dispatcher mounts. Deleting the Function removes it.
   The controller also annotates the dispatcher's pods, which has the kubelet
   refresh that file within seconds instead of a minute or more. The
   trigger carries `status.trigger.since`, the time it was first compiled,
   and the dispatcher's new consumer starts there: writes made in between
   are delivered, not lost.

`kubectl get fn` shows readiness, the compiled filter and the URL. Reasons
for `Ready=False` include `NoProject`, `Building` and `BuildFailed` (first
build from source), `InvalidTrigger`, `InvalidResources`, `InvalidTimeout`, `QuotaExceeded`, `ServiceFailed`, and Knative's own reasons while the
revision rolls out. The API server rejects a Function with both `image` and
`source`, or two triggers.

### Secrets

In the folder of an app on the hosted Flyerbase, [set and destroy ask in the browser](deploy.md#to-the-hosted-flyerbase).

`flyerbase functions secrets` keeps the passwords and keys of a codebase's functions, as Firebase's
command does. `flyerbase functions:secrets:set STRIPE_KEY`, with Firebase's colons, is the same:

```sh
flyerbase functions secrets set STRIPE_KEY -project shop -env prod    # asks for the value
flyerbase functions secrets set SERVICE_ACCOUNT -project shop -env prod -data-file account.json
flyerbase functions secrets get -project shop -env prod
flyerbase functions secrets access STRIPE_KEY -project shop -env prod
flyerbase functions secrets destroy OLD_KEY -project shop -env prod
flyerbase functions secrets prune -project shop -env prod             # deletes those that nothing uses
```

```text
NAME             SET                   USED BY
SERVICE_ACCOUNT  2027-01-01T10:02:11Z  nothing
STRIPE_KEY       2027-01-01T10:01:40Z  on-order, webhook
```

- The codebase is the one that `flyerbase.yaml` in this directory names, or `-codebase`. Its secrets are in
  the Kubernetes Secret `{codebase}-secrets` in the environment's namespace, so each environment has its own.
- The value comes from a prompt that doesn't show it, from `-data-file`, or from the standard input. It is never
  an argument, which your shell would remember. One line break at its end is dropped.
- `set` starts the functions that use the secret again, each in a new revision. Until that one is ready, the one
  before goes on, for the most part with the old value. Jobs take the new value from their next run on.
- Only the newest value is kept. There are no versions to go back to, as Firebase has.
- `destroy` says who still uses the secret. It and `prune` ask first; `-force` goes ahead.
- If something else writes the Secret, such as the External Secrets operator or a Helm chart, `set` and
  `destroy` refuse: change it there.

A function gets only the secrets that it names, each in a variable. The Firebase kit
[writes this](../migrate/firebase-bridge/README.md#deploy-a-whole-codebase) for `defineSecret`:

```yaml
  env:
    - name: STRIPE_KEY
      valueFrom: {secretKeyRef: {name: shop-secrets, key: STRIPE_KEY}}
```

`flyerbase deploy` and `functions deploy` change nothing while one of these isn't set, and say which.
They can only tell if your kubeconfig lets you read Secrets.

The command needs the rights to get, create and update that Secret, to list and patch
`functions.flyerbase.dev`, and to list `batchjobs.flyerbase.dev`. Whoever can read the namespace's Secrets can
read every value, and so can whoever may deploy a function there. Kubernetes encrypts Secrets on its disk only
if the cluster is set up for it; the large clouds do.

### Environment variables

What isn't secret and differs from one environment to the next goes in `.env` files, as on Firebase:

```yaml
# flyerbase.yaml
functions:
  codebase: shop
  files: [functions]
  env: .env
```

`flyerbase deploy -env prod` gives every function the variables of `.env` and then those of `.env.prod`, which
win. One of the two may be missing. A variable that a function's own `env` has stays as it is there.
`flyerbase functions deploy` takes the files with `-env-file`, once for each.

```sh
# .env
PLACE_NAME=Plant Pals      # a comment begins at any #, unless the value is in quotes
COLOR="#2f7d4f"
WELCOME="Hello,\nand welcome"
```

Everyone who can see the `Function` can read these, so keep keys in secrets. A change is a new revision at the
next deploy.

### Memory and CPU

`spec.resources` sets what each instance of a function gets, in the units that
pods use. `requests` is kept free for the instance, and `limits` is the most
that it can use: one that needs more memory is killed, one that wants more CPU
is slowed down.

| You set | An instance gets |
|---|---|
| Nothing | The namespace's defaults. In a namespace that an [`Environment`](projects.md) made: 64Mi and 25m CPU kept free, and at most 512Mi |
| A memory request, no memory limit | That much memory, kept free and as the limit |
| A limit, no request | The limit is kept free, too |

For a function that needs 1 GiB now and then, set `limits: {memory: 1Gi}` and a
smaller request. A change makes a new revision, which a
[rollout](rollouts.md) can move traffic to.

A function that asks for more than a `ResourceQuota` of the namespace allows in
all, counting `minScale` instances, isn't ready: `Ready=False` has the reason
`QuotaExceeded` and names the quota. A request above its limit has the reason
`InvalidResources`. Either way, a revision that already runs goes on. A
function that fits the quota alone, but not beside what else runs in the
namespace, gets Knative's reason for it.

### Timeouts

`spec.timeout` is how long a function may take for one event or one request.
It is the only setting, and each layer takes its limit from it:

| Layer | With `timeout` | Without one |
|---|---|---|
| Dispatcher, for each attempt to deliver an event | that time, starting an instance included | 30 s |
| The function's Knative revision (`timeoutSeconds`, `responseStartTimeoutSeconds`), for each request | that time | what Knative's `config-defaults` says, 5 minutes as shipped |
| The edge route of a [Hosting](hosting.md) site, for a rewrite to a function | the same: it lets a request take up to 10 minutes, so the function's own limit ends it | the same |

- **The maximum is 10 minutes**, for events and for requests. A longer `timeout` sets
  `Ready` to false with the reason `InvalidTimeout` and names the maximum. A
  revision that runs already still answers requests, but the dispatcher sends
  events only to a function that is ready.
- An attempt that takes longer is cut off and counts as failed. It is tried
  again as `maxDeliver` and `backoff` say, and the
  [list of failed events](#dead-letters) says that it timed out. The function
  may have done part of its work by then, so key what it does on `ce-id`.
- A dispatcher that stops, as in an upgrade, cuts off what it is delivering, and
  the next one delivers those events again. The longer a function takes, the
  more often that happens to it.
- `delivery.timeout` is the older setting, for the dispatcher alone. It still
  works in a function without `timeout`. If both are there they have to be the
  same. When it is over 5 minutes the revision gets that time as well, but no
  more than the maximum.

To raise the maximum, an operator changes it in each of these:

1. `max-revision-timeout-seconds` in Knative's ConfigMap `config-defaults`, and
   the `terminationGracePeriodSeconds` of Knative's activator to the same.
2. `-max-timeout` of `flyerbase-functions`, such as `-max-timeout=30m`.
3. For functions behind a site, `edge.functionTimeout` in the environment's
   chart values.

### A cloud identity

On Google Cloud, `cloudIdentity: true` lets a function call Google's APIs as its service
account, with the credentials that client libraries find by themselves (Workload Identity).
There is no key to store. A function without it can't reach the metadata server that gives them out, in a
namespace that an [`Environment`](projects.md) made.

To let one function read one bucket:

1. Give the function a service account of its own, and the role to that account:

   ```sh
   kubectl -n fb-demo-dev create serviceaccount exporter
   gcloud storage buckets add-iam-policy-binding gs://acme-exports --role roles/storage.objectViewer \
     --member "principal://iam.googleapis.com/projects/PROJECT_NUMBER/locations/global/workloadIdentityPools/PROJECT_ID.svc.id.goog/subject/ns/fb-demo-dev/sa/exporter"
   ```

   Or annotate it with `iam.gke.io/gcp-service-account`, to act as a Google service
   account. The migration's
   [reverse bridge](../migrate/firebase-bridge/deploy/reverse-function.yaml) does so, since
   Firestore records who wrote. That one needs `roles/iam.workloadIdentityUser` for
   `serviceAccount:PROJECT_ID.svc.id.goog[fb-demo-dev/exporter]`.
2. In the Function, set `serviceAccountName: exporter` and `cloudIdentity: true`.

**Operators allow it for the cluster**, with a flag of `flyerbase-environments`:

| Cluster | Flag |
|---|---|
| GKE with Dataplane V2, Autopilot too | `-network-metadata-server=169.254.169.254:80,169.254.169.254:8080` |
| GKE without it | `-network-metadata-server=169.254.169.252:988,169.254.169.252:987` |

Set it only where pods get the credentials of their own service account: every node pool
needs Workload Identity. Without that, the metadata server gives out the node's credentials,
to every function that asks. By default the flag is empty, and `cloudIdentity` changes
nothing: calls for credentials time out.

Every function that runs as a service account gets that account's roles, so don't share one.
Whoever can create Functions in the namespace can use each account in it.

**On another cluster**, federate instead of opening a metadata server: the cloud trusts the
cluster's own service account tokens, and the function swaps its token for credentials over the
internet. Google Cloud, AWS and Azure can each do this. A Function has such a token, for the audience
`flyerbase-auth`, in the file that `FLYERBASE_SA_TOKEN_FILE` names: let the cloud accept that audience.

### Public functions

A function that browsers, webhooks or API clients call from the internet says so:

```yaml
spec:
  image: ghcr.io/acme/checkout@sha256:...
  timeout: 5m
  http:
    public: true
    limits: {address: 20}       # requests per second, as in docs/edge.md; optional
```

It is then served at `https://{edge.apiHost}/functions/{name}`, and
`status.publicURL` has the address:

```sh
kubectl get fn checkout -o jsonpath='{.status.publicURL}'
```

- **The request** arrives with its method, query, headers and body as they were
  sent. The path loses `/functions/{name}`, as on Cloud Functions: a request for
  `/functions/checkout/orders?id=1` reaches the function as `/orders?id=1`. `Host`
  is the function's address in the cluster. `X-Forwarded-Host` has the public
  host, and `X-Forwarded-Prefix` has `/functions/{name}`.
- **Tokens** are checked as on the [other routes](edge.md#tokens). A bad one gets
  401, a request without one passes, and the function gets the `Authorization`
  header. Who may do what is for the function to decide. A caller that sends
  a bearer token of its own kind, as some webhooks do, is refused here: use a
  [Hosting rewrite](hosting.md#redirects-rewrites-and-headers), which checks no token.
- **Its own timeout.** The route waits as long as the function's
  [`timeout`](#timeouts), or 5 minutes without one. The gateway gives a client 30 s
  to send the whole request, on every route.
- **Its own limits.** `limits` has `caller`, `address`, `callers` and `guests`, as
  in [the table of the edge](edge.md#requests-per-client). What isn't set comes from
  the environment's `edge.limits.functions`. One function's requests never count
  for another.
- **CORS** is for the function to answer. `OPTIONS` requests reach it.
- **Callable functions.** Firebase's SDK takes the address in place of a region:
  `getFunctions(app, "https://api.example.com/functions")`. It sends Firebase ID
  tokens, so the edge [has to accept them](edge.md#tokens), and so does
  [the function](../migrate/firebase-bridge/README.md#call-it-from-your-app).

- **Another name.** A `Function` has a lower-case name. `http.name: placeOrder` serves it at
  `/functions/placeOrder` too, `status.publicURL` says that address, and `X-Forwarded-Prefix`
  has the one that was asked for. If two functions of an environment want the same name, the
  older one has it, and a function whose own name it is comes before both. The other is served
  under its own name only, and its condition `Public` says `NameTaken`.

A function with a trigger can't be public, since anyone could send it made-up events.
Without `http.public` there is no route, and once it is off again the route goes.

The condition `Public` says if the route is there. It is apart from `Ready`, since the
function serves the cluster without it. `NoEdge` means that the environment isn't
[served at the edge](edge.md#your-own-domains), or that Envoy Gateway was installed after
the Function controller started, which then needs a restart. Other reasons are the
gateway's own. `Backend is disabled` means that Envoy Gateway runs without
[`enableBackend`](edge.md#install-the-edge).

Right after a function has become public for the first time, the edge can answer 503 `no healthy
upstream` for a moment, until it has looked up the address behind the route.

Manifests: [`deploy/crds`](../deploy/crds) and
[`deploy/functions`](../deploy/functions) (controller and RBAC, cluster-wide),
and [`deploy/functions/env`](../deploy/functions/env) (the dispatcher, one
per project env, reading release pointers from `FB_{P}_{E}_ROLLOUTS` for
canary splits, plus the RoleBinding that lets the
[rollouts service](rollouts.md) shift traffic between function revisions). `make generate` regenerates the CRD, deepcopy code and RBAC
from the Go types; CI fails if they are stale. Controller tests run against a
real API server: `export KUBEBUILDER_ASSETS=$(make -s envtest)`.

Templates for Go, Python and TypeScript are in
[`templates/functions`](../templates/functions). A function that an app has on
Firebase can also
[run as it is](../migrate/firebase-bridge/README.md#run-a-firebase-function-as-it-is).

## From source

With `spec.source` instead of `spec.image`, the controller builds the
function with Cloud Native Buildpacks ([ADR-0008](adr/0008-functions-from-source.md)):

```yaml
spec:
  source:
    git: https://github.com/acme/functions   # or archive: https://.../src.tar.gz
    revision: 3f2c1e0                        # branch, tag or commit
    gitSecretName: github                    # optional: keys username, password
    path: publisher                          # directory inside the repository
    env:                                     # buildpack settings, build time only
      - name: BP_NODE_RUN_SCRIPTS
        value: build
```

1. Each distinct `source` is one build, keyed by a hash of the whole block.
   A branch name is fetched once: pin a commit, or change `revision`, to
   build again.
2. The build is a Job in the Function's namespace, `{name}-build-{key}`. An
   init container fetches the source (git or archive) and writes the
   settings to `/platform/env`; the lifecycle's `creator` in a stock Paketo
   builder detects, builds and pushes `{registry}/{namespace}-{name}:{key}`,
   and reports the digest as the container's termination message.
3. The Knative Service runs the image pinned by that digest, so every build
   is a new revision, which the [rollouts service](rollouts.md) can canary.
   `status.image` is what runs and `status.build` the latest build.
4. The `Built` condition tracks the build. While a later build runs, or after
   it fails, the last good image keeps serving and `Ready` stays true. Read
   a failure with `kubectl logs job/{name}-build-{key} --all-containers`, or with
   `flyerbase functions logs {name} -builds`, also after the Job is gone ([logs](#logs)).

### One build for many functions

Each `Function` has a build of its own, unless its source names a `codebase`. All
functions of a namespace with the same codebase and otherwise the same `source` share one
build and one image, and say in `args` what each of them runs:

```yaml
spec:
  source:
    git: https://github.com/acme/app
    revision: 3f2c1e0
    codebase: shop
    env:
      - name: BP_NODE_PROJECT_PATH           # the app's folder, built from the root
        value: functions
  command: [/cnb/lifecycle/launcher]
  args: [node, functions/run.js, placeOrder]
```

- The Job is `{codebase}-build-{key}` and the image `{registry}/{namespace}-{codebase}`.
  `flyerbase functions logs {codebase} -builds` shows what the build wrote.
- Name a commit in `revision`. A function that joins later gets the image that is there,
  and a branch may have moved on by then.
- Without `path` the whole repository is built, so a function can use files outside its own
  folder. `BP_NODE_PROJECT_PATH` tells the Node buildpacks where the app is.
- `command` runs in place of the image's entrypoint. An image from source starts the
  program that its buildpack found, whatever `args` say. The buildpacks' launcher as the
  command runs the program in `args`, with the `PATH` and the dependencies they set up.

The files of a Firebase codebase [have all this](../migrate/firebase-bridge/README.md#build-it-on-the-cluster).

### The registry

The controller's flags choose the registry: `-registry` (such as
`kind-registry:5000/functions` on the local cluster, which `make dev-up`
runs, or an Artifact Registry repository on GKE), `-insecure-registry` for
plain HTTP, `-push-secret` for a `dockerconfigjson` Secret in each function
namespace, and `-builder-image`. Without `-registry`, source is refused with
`BuildFailed`. The [templates](../templates/functions/README.md#deploy) list
what each language's buildpack needs.

## Deploy a whole codebase

`kubectl apply` creates and changes `Function` resources, one by one, and never
deletes one. For a codebase with many functions, keep their resources in files and let
one command make the namespace match them:

```sh
flyerbase functions deploy -namespace fb-acme-prod -codebase shop -dry-run functions/
flyerbase functions deploy -namespace fb-acme-prod -codebase shop functions/
```

```text
place-order: changed
send-mail: created
thumbnails: unchanged
clean-up: not in the files, left as it is (-prune deletes it)
place-order: ready
send-mail: ready
thumbnails: ready
```

- The cluster checks every change first. If it would refuse one, or a [secret](#secrets) isn't set, none is made.
- A function that is as its file says isn't touched, so it gets no new revision.
- The command puts the label `flyerbase.dev/codebase` on each `Function`. It only
  changes those with its own codebase's name, so several codebases can share a namespace
  and none takes a function from another. `-take-over` changes such a function all the
  same, for example one that `kubectl apply` made.
- `-prune` deletes the codebase's functions that the files no longer have.
- `-only place-order,sendMail` deploys just these, by the name of the `Function` or by
  the one in a Firebase codebase.
- Labels and annotations that others have put on a `Function` stay. The whole `spec` is
  the file's.
- It waits up to five minutes (`-wait`) until each function is ready in its new form, and
  ends with an error that says why one isn't. The changes stay then: the revision before
  goes on serving until the new one can.

It uses your kubeconfig, and needs the rights to list, get, create, update and, for
`-prune`, delete `functions.flyerbase.dev` in the namespace. The files of a Firebase
codebase [come from its code](../migrate/firebase-bridge/README.md#deploy-a-whole-codebase).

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

The response body is ignored, except in a [dry run](#dry-run). A function
writes back through the Data API with its own identity, so every write it
makes is authorized and logged, and carries the event it reacted to as its
cause.

## Times and bytes in a document

JSON has no times, bytes, places or references. A document has them as texts or maps
and says beside its fields which ones they are
([value types](data-api.md#batches-and-transactions)). `get` of the
[templates](../templates/functions/README.md) gives that as `types`, and an event has it in its
data. Give it to `set` or `update` with the fields, or a date becomes a plain text for
your app:

```ts
const order = await db.get("orders/o1");
if (order) await db.set("archive/o1", order.data, order.types);
await db.update("orders/o1", { paidAt: "2026-05-01T10:00:00.000000Z" }, { paidAt: "timestamp" });
```

`types` may only name fields that you write. In Go the calls are `db.Set(ctx, path, doc.Data, doc.Types)`
and `db.Update(…)`, in Python `db.set(path, doc["data"], doc.get("types"))`.

## Dry run

During a rollout with mirroring, the dispatcher also sends each event to the
candidate revision with the header `ce-flyerbasedryrun: true`, so the
CloudEvent has the extension `flyerbasedryrun` set to `true`
([rollouts](rollouts.md#event-functions-in-the-dispatcher)). The candidate
must behave as it would for real, but change nothing.

The [templates](../templates/functions/README.md) handle the Data API part.
`handle` gets a per-delivery client (`db`) whose writes carry the event as
their cause. In a dry run:

- reads (`get`) go to the Data API as usual;
- writes (`set`, `update`, `delete`) are recorded, not sent;
- a delivery that succeeds is answered with `200` and a binary-mode CloudEvent
  of type `dev.flyerbase.function.v1.dryrun`, same `id`, `source` and
  `subject` as the trigger, whose data lists the recorded writes:

```json
{"writes": [{"method": "PATCH", "path": "summaries/e1", "updateMask": "seen,title", "body": {"seen": true, "title": "Jazz night"}}]}
```

A failure is answered as usual (400 or 500). Shadow deliveries are never
retried or dead-lettered.

What a function must do itself: skip every other side effect in a dry run.
That covers third-party APIs, webhooks, email, payments, and writes to
anything that is not the Data API. Reads from elsewhere are fine.

Ask `db.Outside` (Go) or `db.outside` (TypeScript, Python) before such a call.
In a dry run it records the call and returns true, and you skip it:

```ts
const entry = { account: "customers", cents: 1250 };
if (!db.outside("POST", ledgerURL, entry)) {
  await post(ledgerURL, entry, { "idempotency-key": `${event.id}-debit` });
}
```

The answer then has, beside `writes`, `"calls": [{"method": "POST", "address": "https://…",
"body": {…}}]`, so a candidate that would post another amount shows up as different.
What you record is compared and shown to operators: put in what matters and leave
out secrets. A call that you only skip, with `db.DryRun()`, `db.dryRun` or
`db.dry_run`, is compared by nobody. The flyer
[publisher](../examples/flyer-triage/functions/publisher) records its update
and skips its webhook this way.

## Conformance

`flyerbase functions conformance <url>` checks a running function against
the protocol above, in any language. It sends binary-mode CloudEvents with
the dispatcher's own request builder and checks that:

- a valid `document.v1.created` event is acknowledged with a 2xx, and again
  when it is delivered a second time (delivery is at least once);
- a dry run is answered `200` with a `dev.flyerbase.function.v1.dryrun`
  event carrying the trigger's id, source and subject, whose data validates
  against [`answers/function.v1.dryrun.schema.json`](schemas/answers/function.v1.dryrun.schema.json);
- a request that is not a CloudEvent gets a 4xx, so it is dead-lettered;
- an event whose JSON data does not parse never gets a 5xx, which the
  dispatcher would retry.

```sh
PORT=8081 go run . &
flyerbase functions conformance http://localhost:8081/
```

CI runs it against the three templates (`hack/function-conformance.sh`).

### Posting only once

An event can come again after your function has done its work, for example when it
stopped before it had answered. If it posts a payment to a ledger, the payment is then
posted twice. Services prevent that with an `Idempotency-Key` header: they enter a
second posting with the same key only once. So each time the event comes, your function
has to send the same key for the same posting.

**Make the key of the event's id (`ce-id`) and of which posting of that event it is**,
such as `01J8...-debit` and `01J8...-credit`. A random key, or one with the time in it,
is another one at each delivery. The id alone isn't enough once an event leads to two
postings.

`-outside` plays such a ledger and checks it. Start your function with that address as
the one that it posts to:

```sh
PORT=8081 LEDGER_URL=http://127.0.0.1:9099 go run . &
flyerbase functions conformance -outside 127.0.0.1:9099 http://localhost:8081/
```

The ledger answers each `POST`, `PUT`, `PATCH` and `DELETE` with 201 and `{}`. Those are
postings. Any other method gets 200 and `{}` and doesn't count. After the checks above
come two more:

- `posts-once` delivers an event and breaks the delivery off at the first posting, as a
  crash would. Then it delivers the same event twice more, each time to the end. It
  fails, and says at which posting and why, if a posting had no `Idempotency-Key`, if a
  key came again with another method, address or body, if the same posting came under
  more keys than within a single delivery, or if the last delivery brought a new key.
  Sending nothing the second time is fine. If nothing was posted at all, it fails too.
- `dry-run-posts-nothing` delivers another event as a [dry run](#dry-run) and fails if
  the function posted.

Bodies are compared byte for byte, so leave out what changes, such as the time of
sending.

If your function does nothing with the usual event, give it one with `-event FILE`: an
[event](events.md) in CloudEvents' JSON. All checks send that one. These two give it new
ids, so that a function that remembers what it has seen takes it for a new one.

#### Who remembers what, and for how long

Flyerbase promises that each event reaches your function at least once, always with the
same `ce-id`. It can't promise once: when a function dies, nobody but the service
it called knows whether the call went through. These bring an event again:

| What | How long after the event |
|---|---|
| No answer, a timeout, or 5xx, 408 or 429 | Until the attempts run out (5 by default, longer with `Retry-After`) |
| The dispatcher stops before it has noted the answer | As soon as it, or another replica, is back |
| [`functions resend`](#dead-letters) on a dead letter | Up to 14 days after it was dead-lettered |
| A trigger with a new name and a start in the past | As long as the log keeps the event |

The dispatcher remembers which events are done as the position of the trigger's consumer
in the log. It is stored with the log, so it outlives a restart, but it belongs to the
trigger's name. A trigger with a new name knows nothing of what the old one did.
[`flyerbase replay`](rollouts.md#replaying-recorded-events) isn't in the table: it only
makes dry runs.

So the memory that keeps a posting from being entered twice is the other service's. Ask
its documentation how long it keeps an `Idempotency-Key`. **It has to be longer than the
longest way in the table that you use**, so 14 days and more with `resend`. Many services
keep keys for only a day. The Data API is no substitute: it recognizes a repeated
write for 2 minutes only.

#### If the key is forgotten, or the service takes none

Keep your own record, one document per posting, named after the key:

1. Before the call, create it with the state `started` and all that identifies the
   posting: the amount, the account, and a reference that you also send to the service.
2. After the call, set it to `done` with the service's own number for it.
3. If the event comes and the record is `done`, answer 200 and post nothing.
4. If it is `started`, the outcome is unknown. Look the posting up at the service by your
   reference. If it is there, go on with step 2. If it certainly isn't, post it.
5. If the service can't say, don't guess. Set the record to `unclear`, answer 200, and let
   a person compare it with the service's statement.

The document `started` shows only that a delivery began. Two deliveries can be under way at
the same time if the first one took longer than its timeout, so wait at least
that long before step 4.

Flyerbase tests this with a function whose process is killed just after a ledger has
entered a posting, again and again, while the dispatcher restarts too, and then delivers
everything a second time (`TestPostsOnceThroughCrashesAndReplays`): each posting is entered
once. The same function with random keys posts twice.

## Dead letters

An event is dead-lettered when the function rejects it, when retries run out
(5 attempts by default), when it cannot be parsed, or when its chain is
already `event.MaxHops` (16) deep, because anything the function wrote in
response would be over the limit. Dead letters go to the stream
`FB_{P}_{E}_DLQ` on `fb.{project}.{env}.dlq.{trigger}`, kept 14 days, with
headers `Flyerbase-Reason` (`rejected`, `retries-exhausted`, `unparseable`,
`too-many-hops`), `Flyerbase-Status`, `Flyerbase-Attempts`,
`Flyerbase-Timeout` (if the last attempt ran past it),
`Flyerbase-Source-Stream` and `Flyerbase-Source-Sequence`.

`flyerbase functions failed` lists them, the newest first, whether they came
from a document, a schedule or a task queue:

```console
$ flyerbase functions failed -project demo -env dev
4712-9c1e  fn-mail        2027-01-03T08:00:07Z  rejected           status 401  1 attempt
4711-03fa  fn-thumbnails  2027-01-03T08:00:00Z  retries-exhausted  status 503  5 attempts
$ flyerbase functions failed 4712-9c1e          # this one, with its event
$ flyerbase functions resend 4712-9c1e          # once more, to fn-mail only
$ flyerbase functions resend -function fn-mail  # all that fn-mail failed on
$ flyerbase functions forget 4712-9c1e          # off the list, and its event is deleted
$ flyerbase functions forget -function fn-mail  # the same for all that fn-mail failed on
```

- Each line starts with the failure's id. `-function` takes the whole name of
  a trigger (`fn-{name}` for a `Function`), and `-json` prints an array of
  `id`, `function`, `failedAt`, `reason`, `status`, `attempts` and
  `sentAgain`. `status` is missing if the function gave no answer. If it took
  longer than its [timeout](#timeouts), the line says `timed out after 2m0s`
  instead of a status, and the JSON has that time as `timedOut`.
- An event can hold personal data, so only `failed <id>` prints one. With
  `-json` it is the field `event`, a string if it isn't JSON.
- `resend` has the dispatcher deliver the event to the function that failed,
  at the address its trigger has now, and to no other. The function gets the
  same event with the same `ce-id`, under the trigger's `timeout`,
  `maxDeliver` and `backoff`; `Flyerbase-Delivery-Attempt` starts at 1 again.
  `concurrency` and `rateLimit` hold for new events and those sent again
  together. An `ordered` trigger gets those sent again one at a time, in the
  order in which they failed, but between new events.
- A failure leaves the list once the function has answered 2xx. Until then it
  is marked `sent again`, and sending it once more is an error. If it fails
  again, it is listed once, under the same id, with the new reason. Nothing is
  sent again by itself.
- `unparseable` and `too-many-hops` can't be sent again, nor can the failures
  of a trigger that is gone. `resend -function` names those that can't go and
  sends the others; it is an error only if none goes.
- `resend` needs a running dispatcher that has the trigger. If the last one
  has stopped, it waits up to 10 seconds for the next, and is an error then.
  What was sent again before that isn't lost: the next dispatcher delivers it.
  If that one no longer has the trigger, or the trigger is removed before the
  function has answered, the failure is no longer marked `sent again`.
- `forget` takes a failure off the list for good and overwrites its event in the
  stream, whatever the reason was. Nobody can send it again. The document, schedule or
  task that the event came from stays as it is. It needs no dispatcher.
- What is `sent again` is left alone until the function has answered: `forget <id>` is an
  error then, and `forget -function` names each one that is left, lets go of the others
  and exits with 1. If one person forgets a failure while another sends it again, one
  of the two gets an error.
- If `forget` was stopped in the middle, a failure that is still on the list can't be sent
  again any more. Run `forget` once more.
- Fourteen days are counted from the first failure, also for an event that
  failed again: its content is stored once, and `resend` only adds messages
  that name it, on `fb.{project}.{env}.dlq.{trigger}.resend.{sequence}` and
  `.failed.{sequence}` in the same stream. `forget` leaves one on the first of these.

## How far a function is

`flyerbase functions status` prints a line for each function that listens to
something, so that one that has nothing to do looks different from one that is
behind or keeps failing:

```console
$ flyerbase functions status -project demo -env dev
FUNCTION       WAITING  OLDEST                             WORKING  TRIED BEFORE  LAST FINISHED         FAILED  DISPATCHER
fn-mail        1204     2027-01-03T08:00:07Z (12m3s ago)   20       4             2027-01-03T08:12:09Z  2       runs
fn-thumbnails  0        -                                  0        0             2027-01-03T07:58:41Z  0       runs
$ flyerbase functions status fn-mail            # with what it listens to and its limits
$ flyerbase functions status -fail-over 100     # an error if more than 100 events wait for one
```

- It reads over NATS what the server knows of each function's consumer. No event
  is taken away, delayed or started by it, and what is in one is never printed.
- Functions on documents, files, schedules, task queues and flags are all in the
  list. On a sharded database a function is one line, with its shards added up.
- `WAITING` are events that the function hasn't been given yet, among them ones
  that `events` or `fields` leave out: the dispatcher passes over those when it gets
  there. A task that is planned for later doesn't wait yet (`flyerbase tasks list`).
- `WORKING` also has the events that wait for their next attempt, and
  `TRIED BEFORE` counts those of them that are in their second attempt or a later one.
- `LAST FINISHED` is when an event was last taken or given up on, and `-` if that
  never was, or not since the NATS server started.
- `FAILED` is how many are on the [list of failed events](#dead-letters).
- If no dispatcher runs that has the function's trigger, the last column says so.
- `-json` prints an array, or with a name one object, with `name`, `listensTo`,
  `dispatcher`, `waiting`, `oldestWaiting`, `working`, `retried`, `lastFinished`,
  `failed`, `timeLimit`, `attempts` and `atOnce`. A time that there isn't is left out.

### How far one change got

An order was paid and the mail never came. `flyerbase functions reached` takes the
newest change of a document, or with `-version` another one of its
[history](data-api.md#what-happened-to-a-document), and says how far each function is
that listens to it:

```console
$ flyerbase functions reached orders/o1 -project demo -env dev
orders/o1  version 4712  updated  2027-01-03T08:00:00Z
fn-mail    failed    4713-9c1e  retries-exhausted  status 503  5 attempts
fn-search  waiting
fn-stock   finished
```

| Word | The function |
| --- | --- |
| `waiting` | hasn't been given the change yet |
| `given` | has it, and may still be working on it. NATS only says up to where all is done, so this is also the word for a change that is done while an earlier one isn't |
| `finished` | is done with it, or had nothing to do because its `events`, `fields` or path leave the change out |
| `failed` | failed on it: the change is on the [list of failed events](#dead-letters), under this id |
| `sent again` | failed on it, and it was sent once more |
| `newer` | began to listen only after the change, so it never gets it |

- Functions that listen to other documents, files, schedules or queues aren't in the
  list. If none listens, it says so.
- A document that was deleted or erased works too. One that the log doesn't have, or a
  version of it, is an error.
- `-database` and `-shards` say which log it is, as for `flyerbase data history`.
- `-json` prints one object with `path`, `version`, `change` (`created`, `updated`,
  `deleted` or `erased`), `time` and `functions`, each with `name` and `state`, and with
  `id`, `reason`, `status` and `attempts` if it failed. A `status` of 0 means that the
  function gave no answer.
- It only reads. No event is taken, delayed or sent by it, and what is in the document is
  never printed.

## Triggers

Each trigger is a durable JetStream consumer on the commit log (or another
event stream) whose subject filter is the compiled path pattern, so NATS does
the matching: `posts/{id}` becomes `fb.{p}.{e}.db.{d}.doc.posts.*` and never
sees `posts/p1/comments/c1`. A trigger can also list event types.

These are [Eventarc's path patterns](https://docs.cloud.google.com/eventarc/docs/path-patterns),
which Firebase's functions have:

| `path` | Starts for |
|---|---|
| `users/{uid}` or `users/*` | each document of `users` |
| `users/{uid}/{rest=**}` | everything below a user, at any depth, but not the user |
| `users/{uid=a*}` | users whose ID starts with `a`; a segment may have one `*` |
| `{path=**}/comments/{id}` | each document of any collection `comments`, at the top or below a document |

A subject filter can't say the last two. Then the dispatcher gets more events than the function
and passes over the others, as for [`fields`](#only-when-a-field-changes): `path` in the trigger
of the file, here `users/a*` and `**/comments/*`. A function on `{path=**}/comments/{id}` makes it
look at every write of the database. A path can have one `**`.

| Setting | Default | |
|---|---|---|
| `maxDeliver` | 5 | attempts before dead-lettering |
| `backoff` | 1s, 5s, 30s | delay before retry n; the last repeats |
| `timeout` | 30s | per attempt; from a `Function` it is its [`spec.timeout`](#timeouts) |
| `concurrency` | 20 | in flight per dispatcher replica |
| `maxAckPending` | `concurrency` | in flight across all replicas: the function's total budget |
| `ordered` | false | one event at a time, in log order, retries included |
| `rateLimit` | none | deliveries per second per dispatcher replica |

`flyerbase-dispatcher -config triggers.json` reads triggers from a file and
reloads it when it changes. The controller writes that file through the
ConfigMap. [On your computer](#try-your-functions-on-your-computer), `flyerbase
functions triggers` writes it from your Function files. It can also be written by hand:

```json
{"triggers": [{"name": "publish-events", "stream": "FB_DEMO_DEV_DB_DEFAULT",
  "filter": "fb.demo.dev.db.default.doc.events.*",
  "types": ["dev.flyerbase.document.v1.updated"],
  "url": "http://publisher.fb-demo-dev.svc.cluster.local", "timeout": "15s"}]}
```

Changing a trigger keeps its consumer's position; removing it deletes the
consumer. On a sharded database, `flyerbase-dispatcher -shards N` runs each
document trigger as one consumer per shard (see [scaling](scaling.md)).

### Only when a field changes

A function on a document runs on every write to it. With `fields`, in
`trigger.document` of a Function or in a trigger of this file, it only gets an
update if one of these fields is different after it:

```json
{"triggers": [{"name": "mail-status", "stream": "FB_DEMO_DEV_DB_DEFAULT",
  "filter": "fb.demo.dev.db.default.doc.orders.*", "fields": ["status", "address.city"],
  "url": "http://mail-status.fb-demo-dev.svc.cluster.local"}]}
```

- A field is a path as in the [Data API](data-api.md), with backticks around a name
  such as `` `first name` ``. A map counts as changed if anything in it is.
- Values are compared as they are stored: the same text written again is no
  change, `1` and `"1"` are different, and a field that comes or goes is a change.
- A document that is created runs the function if it has one of the fields, and
  one that is deleted if it had one. One that is erased always does, if `types`
  has it, since that event doesn't say what was in the document.
- An event that the function doesn't get counts as done. It isn't tried again,
  isn't on the list of failed events and takes nothing of `rateLimit`.
- An event has the [types](events.md) of the values after it, not of those before.
  A value that only gets another type and reads the same, such as a string that
  becomes a timestamp, counts as a change if nothing else in the document changes.
- Only documents have fields: with a storage, schedule, queue or flag trigger,
  `fields` is an error.

### Files

```yaml
trigger:
  storage:
    bucket: uploads
    prefix: users               # a folder; without it, the whole bucket
    events: [finalized, deleted]    # without it, finalized alone
```

- `finalized` is an upload that is complete, also one over a file that was there, and a
  copy. `deleted` is a file that is gone. Their events are `object.v1.finalized` and
  `object.v1.deleted` ([Storage](storage.md)).
- A [rename](storage.md#copying-and-renaming) sends both: a `deleted` for the old name and a
  `finalized` for the new one. If only one of the names is under `prefix`, only that event
  comes.
- Without `events`, a storage trigger gets uploads alone. That differs from a document
  trigger, which gets every write.

### Schedules

A trigger with `schedule` instead of `stream` and `filter` runs a function
on a timetable, on JetStream message schedules
([`internal/schedule`](../internal/schedule), issue #137):

```json
{"triggers": [{"name": "nightly-digest", "url": "http://digest.fb-demo-dev.svc.cluster.local",
  "schedule": {"cron": "0 0 2 * * *", "timeZone": "America/New_York"}}]}
```

- `cron` has six fields, seconds first, or is a shorthand such as `@daily`
  or `@hourly`; `timeZone` is an IANA zone (default UTC). Or set `every`, an
  interval of at least `1s`, such as `"15m"`.
- The dispatcher keeps one definition per schedule, named after the trigger,
  on `fb.{p}.{e}.schedule.def.{name}` in the `FB_{P}_{E}_SCHEDULES` stream.
  NATS publishes a `dev.flyerbase.schedule.v1.fired` event to
  `fb.{p}.{e}.schedule.fired.{name}` each time it comes due, and the trigger
  delivers it like any other event, with retries and dead letters. The data
  is `{"schedule", "cron", "every", "timeZone"}`.
- Each firing gets its own event id, `schedule-{name}-{sequence}`, and the
  time it fired, so retries of one firing share an id and handlers can
  deduplicate on it.
- Every dispatcher replica applies the definitions after each reload. An
  unchanged definition is left alone, so a reload does not restart an
  interval. Removing the trigger removes its schedule. Fired events are kept
  for 7 days.
- A firing that comes due while the function is down is kept in the stream
  and delivered once the function is back.

On a `Function`, the same settings go under `trigger.schedule`; the
controller compiles it into the trigger `fn-{name}` with its schedule:

```yaml
spec:
  trigger:
    schedule:
      cron: "0 0 9 * * MON-FRI"     # or every: 15m
      timeZone: America/New_York
```

The API server rejects a schedule with both `cron` and `every`, or next to
another trigger kind; a cron, interval or time zone the scheduler can't use
makes the Function `Ready=False` with reason `InvalidTrigger`.

To see an environment's schedules, or to start one now, for example to try it:

```sh
flyerbase schedules list -project acme -env prod
flyerbase schedules run nightly-digest -project acme -env prod   # prints the event's id
```

```text
NAME               TIMETABLE    TIME ZONE         LAST FIRED                  NEXT
fn-nightly-digest  0 0 2 * * *  America/New_York  2026-12-27T02:00:00-05:00   2026-12-28T02:00:00-05:00
fn-sync-venues     every 15m    UTC               not yet, or no longer kept  not known yet
```

- `list` goes by the events that NATS still has. `NEXT` is what NATS said when the
  timetable last fired, so it isn't known before the first time, nor after a change of
  the schedule until it fires again. Starts by hand don't count.
- `run` takes a schedule's name or its Function's. The function gets the same event as at
  its regular time, with retries as usual. Each start has an event id of its own,
  `schedule-{name}-run-{unique id}`, and the timetable goes on as it was.

### Topics

A topic hands a message to every function that subscribes to it, like Pub/Sub and Firebase's
`onMessagePublished` ([`internal/topics`](../internal/topics)). A `Function` subscribes with
`trigger.topic`:

```yaml
spec:
  trigger:
    topic:
      name: user-signed-up
```

Services, agents and functions publish through the Data API, which the edge routes at `/v1/topics/`:

```sh
curl -X POST https://$HOST/v1/topics/user-signed-up/messages \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"json": {"uid": "alice"}, "attributes": {"plan": "free"}}'
# 201 {"id":"01MB26GQJCNENHQVDYVQG6GBCH"}
```

A message has `json`, any JSON value, or `data`, bytes in base64, and up to 100 string `attributes`. Attributes
alone will do. A request can have up to 1 MiB. The answer comes once the message is stored. The Go SDK has
[`Publish`](sdk-go.md#topics). The rules decide each publish as action `publish` on `EventTopic::"{topic}"`
([rules](rules.md#topics)), so a ruleset that doesn't declare them keeps every topic closed.

The function gets a `dev.flyerbase.topic.v1.published` event with this data:

```json
{"topic": "user-signed-up",
 "message": {"json": {"uid": "alice"}, "attributes": {"plan": "free"},
   "messageId": "01MB26GQJCNENHQVDYVQG6GBCH", "publishTime": "2026-12-30T00:44:25.118Z"}}
```

- A topic needs no setup. It is there once somebody publishes or subscribes. Its name has the form that Pub/Sub
  asks for: 3 to 255 letters, digits and `-_.~+%`, a letter first.
- Every subscriber gets each message at least once, with its own retries, backoff and
  [list of failed events](#dead-letters). One that fails holds up no other, and a message that is sent again goes
  to that subscriber only. `messageId`, which is the event's id too, stays the same at every delivery.
- Messages come in any order. With `delivery.ordered` a function gets the topic one message at a time, in the order
  in which they were stored. There are no ordering keys: a publish with one is refused.
- A subscriber gets what is published from the moment that its Function is ready. What came before, and what is
  published to a topic without subscribers, isn't delivered. It is kept for 7 days in the stream, where
  [`flyerbase replay`](rollouts.md#replaying-recorded-events) can read it for a dry run.
- All topics of a project env share the stream `FB_{P}_{E}_TOPICS`, one subject per topic,
  `fb.{p}.{e}.topic.{name}`. A subscriber that is more than 7 days behind misses what is older.

### Users

A trigger `user` runs a function when somebody signs up or is deleted, like Firebase's `auth.user().onCreate` and
`onDelete`, for a welcome mail or a profile document:

```yaml
spec:
  trigger:
    user:
      events: [created]   # and deleted; empty means both
```

| Event | When | Data |
|---|---|---|
| `auth.v1.userCreated` | The first sign-in, also an anonymous one, or [a server](auth-api.md) made the user | The user's record: `uid`, `anonymous`, `email`, `displayName`, `providers`, `roles`, `claims`, `createdAt` and so on |
| `auth.v1.userDeleted` | They were deleted, or [erased](erasure.md#identity) | `uid` and `deletedAt`, nothing else |

- People who had their account elsewhere before aren't new, and start no function for `created`:
  [imported users](auth-api.md#importing-users), and whoever comes in under the uid that they had
  ([`preserveSubject`](auth-api.md#keeping-upstream-uids)). Their events have the attribute `imported`.
- Somebody who starts anonymously is new then. When they sign in with an account later, they keep their uid, and no
  function runs again.
- An erasure waits until the function has had the user's events or has failed on them for the last time, as
  [for documents](erasure.md). An event that failed for good is
  in the [list of failed events](#dead-letters) for up to 14 days, with the user's record if it is `created`.
- The function gets users from the moment that it is ready. Those who are here already start nothing.

### Jobs

A trigger `job: {name: export}` brings the event `job.v1.finished` for each run of that
[job](jobs.md) that has ended, whether it succeeded, failed, timed out or was canceled. Jobs are
for work that takes longer than a function may.

### Task queues

A trigger with `queue` delivers the tasks enqueued on that queue, like
Cloud Tasks or Firebase's `onTaskDispatched` ([`internal/tasks`](../internal/tasks),
issue #140):

```json
{"triggers": [{"name": "fn-thumbnails", "url": "http://thumbnails.fb-demo-dev.svc.cluster.local",
  "queue": "thumbnails", "rateLimit": 5, "concurrency": 2, "maxDeliver": 10}]}
```

- All queues of a project env share the work-queue stream `FB_{P}_{E}_TASKS`,
  one subject per queue, `fb.{p}.{e}.task.q.{queue}`. A task leaves the
  stream when its function answers 2xx; until then it is retried with the
  trigger's `backoff` and dead-lettered after `maxDeliver`. A queue's
  consumer starts at its oldest waiting task, so tasks enqueued before the
  function was deployed are delivered.
- `tasks.Env.Enqueue(queue, Task{Data, ID, At or Delay})` adds a
  `dev.flyerbase.task.v1.dispatched` event. An `ID`
  is the event id, and [a second task with it is dropped](#task-ids). A
  delayed task waits as a one-shot message schedule (second precision) and
  is published to the queue when due.
- `rateLimit` caps deliveries per second on each dispatcher replica, with a
  burst of the same size, and works on any trigger. `concurrency` and
  `maxAckPending` bound how many tasks run at once.
- A queue has one trigger: a work-queue stream refuses two consumers on the
  same subject. `flyerbase replay` does not read task queues.

On a `Function`, `trigger.task` delivers a queue, named after the Function
unless `queue` is set, and `delivery.rateLimit` takes a count per second,
minute or hour:

```yaml
spec:
  trigger:
    task: {}                        # or task: {queue: thumbnails}
  delivery:
    rateLimit: 5/s
    concurrency: 2
```

A Function name with a dot needs an explicit `queue`; otherwise the Function
is `Ready=False` with reason `InvalidTrigger`, as is a rate of zero.

Apps, agents and functions enqueue through the Data API, which the edge
routes at `/v1/queues/`:

```sh
curl -X POST https://$HOST/v1/queues/thumbnails/tasks \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"id": "photo-42", "data": {"photo": "photos/42.jpg"}, "scheduleDelaySeconds": 60}'
# 201 {"id":"photo-42","at":"2026-12-19T10:01:00Z"}; a repeat id answers "duplicate": true
```

`data` is required; `id`, and `scheduleTime` (RFC 3339) or
`scheduleDelaySeconds` (at most 30 days ahead), are optional. The rules decide each enqueue as action `enqueue` on
`TaskQueue::"{queue}"` ([rules](rules.md#task-queues)), so a ruleset that
doesn't declare them keeps every queue closed.

#### Task ids

An id is taken in its queue for as long as its task is waiting, planned or in progress, also between
two attempts, and for 10 minutes after the task finished, was dead-lettered or was deleted. An
enqueue with an id that is taken adds nothing and changes nothing, whatever its data and time. It
says so, and what became of the task that has the id:

```text
201 {"id":"photo-42","duplicate":true,"pending":true,"at":"2026-12-19T10:01:00Z"}   it is still there, and was planned for then
201 {"id":"photo-42","duplicate":true,"pending":true}                               it is still there, and was due at once
201 {"id":"photo-42","duplicate":true}                                              it finished less than 10 minutes ago
```

So an id made from the work, such as a document's id and version, keeps a trigger that is delivered
twice from adding two tasks, however long the first one waits. A task that somebody sends again from
the [failed events](#dead-letters) doesn't take its id again.

The function can still get a task more than once, as any event: an id only keeps a second task out
of the queue. The taken ids are in the stream `FB_{P}_{E}_TASKIDS`.

To see what is in the queues, ask from a terminal. This goes over NATS, as `flyerbase
functions failed` does, and the rules play no part:

```sh
flyerbase tasks list
flyerbase tasks list thumbnails
flyerbase tasks show thumbnails photo-42
```

The first one prints a line for each queue that has tasks, with who takes them. The second one prints the
tasks of one queue, the oldest first: the id, when it was added, and when it is due if it is planned. Those are the 100
oldest, unless `-limit` says otherwise. The third one prints one task with what is in it.

```text
QUEUE       WAITING  OLDEST                IN PROGRESS  PLANNED  NEXT DUE              FUNCTION
receipts    12       2026-12-19T09:14:07Z  0            0        -                     no function
thumbnails  3        2026-12-19T10:00:21Z  2            1        2026-12-19T10:01:00Z  fn-thumbnails
```

A task is in progress from when its function is first given it until it leaves the stream, also between two
attempts and after the last one. A planned one waits for its time, and then goes into the queue as a
new one. A list never has what is in a task, since that can be personal data. `-json` prints all of
it for a program. Looking changes nothing: no task is delivered, delayed or taken away.

To take a task out of its queue, such as one that its function keeps failing on, or to empty a queue:

```sh
flyerbase tasks delete thumbnails photo-42
flyerbase tasks delete thumbnails -all
```

The function doesn't get those tasks again, whether they waited, were planned or were in progress. An attempt that
runs at that moment isn't stopped, so the command names the tasks that the function had been given. If that attempt
fails for good, the task still gets onto the list of failed events. What is added once `-all` has
begun stays in the queue. A new task with the id of one that was taken out is dropped until 10 minutes after
it was taken out ([task ids](#task-ids)). `-json` prints the ids of the tasks that were taken out.

#### Trying queues on your computer

`flyerbase-emulator` serves `POST /v1/queues/{queue}/tasks` beside the Data API,
decided by the ruleset it was started with. A ruleset needs `TaskQueue` and the
`enqueue` action before anyone can put work into a queue:

```sh
mkdir -p rules
cat > rules/schema.cedarschema <<'EOF'
entity User = { roles: Set<String>, emailVerified: Bool };
entity Guest;
entity Agent = { roles: Set<String> };
entity Workload = { roles: Set<String> };
entity TaskQueue;
type RequestContext = { now: datetime, updateMask?: Set<String>, limit?: Long };
action enqueue appliesTo {
  principal: [User, Agent, Workload, Guest],
  resource: [TaskQueue],
  context: RequestContext,
};
EOF
cat > rules/queues.cedar <<'EOF'
permit (principal is User, action == Action::"enqueue", resource == TaskQueue::"thumbnails");
EOF
```

Start the emulator with that ruleset (add `-data ./emu-data` to keep waiting
tasks across a restart), and start a local HTTP listener that stands in for your
function:

```sh
go run ./cmd/flyerbase-emulator -rules rules
```

```sh
python3 -c '
from http.server import BaseHTTPRequestHandler, HTTPServer
class H(BaseHTTPRequestHandler):
    def do_POST(self):
        print(self.rfile.read(int(self.headers.get("Content-Length", 0))).decode(), flush=True)
        self.send_response(200); self.end_headers()
HTTPServer(("127.0.0.1", 8095), H).serve_forever()
'
```

Write a triggers file for that queue and listener, copy the
`export FLYERBASE_NATS_URL=...` line the emulator printed, and start
`flyerbase-dispatcher` with the emulator's project and environment:

```sh
cat > triggers.json <<'EOF'
{"triggers": [{"name": "fn-thumbnails", "queue": "thumbnails", "url": "http://127.0.0.1:8095"}]}
EOF
go run ./cmd/flyerbase-dispatcher -nats "$FLYERBASE_NATS_URL" -project demo -env emulator -config triggers.json
```

Enqueue a task and watch it arrive at the local listener (or inspect it while it
waits with `flyerbase tasks list -project demo -env emulator`):

```sh
TOKEN=$(printf '{"sub":"alice"}' | base64 | tr -d '=' | tr '/+' '_-')
curl -X POST http://127.0.0.1:8090/v1/queues/thumbnails/tasks \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"id": "photo-42", "data": {"photo": "photos/42.jpg"}, "scheduleDelaySeconds": 5}'
```

## Try your functions on your computer

The emulator can start your functions, their triggers and sign-in with one command: see
[The whole stack on one machine](local-stack.md). This is the same in steps, for when you want
to start each part yourself.

`flyerbase functions triggers` makes the dispatcher's list of triggers from the same
`Function` files that a cluster gets, but with an address on your computer for each
function. With it, the emulator and the dispatcher, a write wakes your function as it
would on a cluster, with the same filter, tries, waits and limits.

Start the emulator, in a clone of this repository, with an address for its log:

```sh
go run ./cmd/flyerbase-emulator -rules examples/quickstart/rules -types notes=Note -nats 127.0.0.1:4222
```

Start your function in another shell. This one stands in for it, and prints what it gets:

```sh
python3 -c '
from http.server import BaseHTTPRequestHandler, HTTPServer
class Function(BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers["Content-Length"])).decode()
        print(self.headers["ce-type"], self.headers["ce-subject"], body, flush=True)
        self.send_response(204); self.end_headers()
HTTPServer(("127.0.0.1", 9000), Function).serve_forever()
'
```

In a third shell, write its `Function` file, if you don't have one yet, make the list of
triggers and start the dispatcher. The emulator's environment is `emulator`, and that of
the other commands is `dev` unless you say so:

```sh
mkdir -p functions
cat > functions/on-note.yaml <<'EOF'
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: on-note
spec:
  image: ghcr.io/example/on-note:v1
  trigger:
    document:
      path: notes/{id}
      events: [created]
EOF
go run ./cmd/flyerbase functions triggers -env emulator -url on-note=http://127.0.0.1:9000 functions/ > triggers.json
go run ./cmd/flyerbase-dispatcher -nats nats://127.0.0.1:4222 -env emulator -config triggers.json
```

Then write a note. The function prints the event a moment later:

```sh
ALICE=$(printf '{"sub":"alice"}' | base64 | tr -d '=' | tr '/+' '_-')
curl -X POST localhost:8090/v1/documents/notes/n1 -H "Authorization: Bearer $ALICE" \
  -H 'Content-Type: application/json' -d '{"owner":"alice","text":"hello"}'
```

- A function gets only what happens after its trigger is there, so start the dispatcher
  before you write. It reads `triggers.json` again when that changes.
- Name files, which are read whatever they are called, or directories, of which every
  `.yaml` and `.yml` file counts, also further below. What isn't a `Function` is passed over.
- Give `-url NAME=URL` once for each function that you run. The command names every
  function without one, or without a trigger, on standard error, and leaves it out.
- `-project` and `-env` decide where the events come from, and the namespace in a file
  doesn't. Take those that the emulator prints.
- If a trigger isn't valid, two functions have one name, a `-url` names no function, or a
  file can't be read, the command ends with an error and prints no list. A setting that a
  `Function` doesn't have is such an error too, as with `kubectl apply`.
- A function with a `storage` trigger runs after an upload to the emulator, if the ruleset
  lets somebody upload: see [Files on your computer](storage.md#files-on-your-computer).

## Logs

Write to standard output or standard error, a line for each thing that happened. A line that
is a JSON object with `severity` and `message` can be searched by its other fields, as with
Firebase's `logger` or on Cloud Run:

```json
{"severity":"ERROR","message":"card refused","code":"E42","order":{"id":"o1"}}
```

`kubectl logs` shows a function's lines only while it has a pod. With
[the log store](observability.md#function-logs) they stay for two weeks:

```sh
flyerbase functions logs pay -project acme -env prod -since 24h -severity WARNING -field code=E42
flyerbase functions logs pay -project acme -env prod -builds
```

[Observability](observability.md#function-logs) has the names under which lines are found,
there and in a cloud's own log service, how to count them and alert on them, and how
people without access to the cluster read them.

## Metrics

`flyerbase.dispatch.deliveries` and `flyerbase.dispatch.latency` by trigger
and outcome, and `flyerbase.dispatch.dead_letters` by trigger and reason, on
`/metrics`. Each delivery is a span named `dispatch.deliver`, a child of the
writer's span.
