# Rollouts

Every deployable artifact in Flyerbase is an immutable revision. A rollout
moves a target from its stable revision to a candidate in steps, checks
metrics as it goes, and either promotes the candidate or rolls back. The
engine is `internal/rollout`; the decision is
[ADR-0011](adr/0011-rollout-engine.md).

## Model

| Type | Meaning |
|---|---|
| `Spec` | `id`, `kind` (`ruleset`, `function`, `agent`, ...), `target`, `stable`, `candidate`, `strategy` |
| `Step` | `weight` (0 to 100), `mirror` (shadow copy to the candidate), `hold`, `pause` |
| `Check` | A PromQL query with `max` or `min`, `failureLimit`, `requireData` |
| `Status` | `phase` (Progressing, Paused, Promoted, RolledBack), `step`, `weight`, `mirror`, `message` |

Queries can use `{{stable}}`, `{{candidate}}`, `{{rollout}}` and `{{target}}`.

```go
spec := rollout.Spec{
    ID: "publisher-00002", Kind: rollout.KindFunction, Target: "publisher",
    Stable: "publisher-00001", Candidate: "publisher-00002",
    Strategy: rollout.Canary(5*time.Minute, rollout.Check{
        Name:  "error-rate",
        Query: `sum(rate(fn_errors_total{revision="{{candidate}}"}[1m])) / sum(rate(fn_calls_total{revision="{{candidate}}"}[1m]))`,
        Max:   ptr(0.01),
    }),
}
mgr := rollout.NewManager(&rollout.Controller{
    Routers: map[rollout.Kind]rollout.Router{rollout.KindFunction: knativeRouter},
    Metrics: rollout.Prometheus{URL: "http://prometheus:9090"},
    Emitter: logEmitter,
})
mgr.Start(ctx, spec)
go mgr.Run(ctx)
```

`rollout.Canary(hold)` shadows, then serves 5, 25 and 50 percent before
promoting. `rollout.BlueGreen()` previews at 0 percent and waits for `Resume`.

## Releases

A release moves several targets together: kind `release` with `members`
instead of `target`, `stable` and `candidate`. Every step applies to all
members, checks can name a member's revisions as `{{candidate.<target>}}` and
`{{stable.<target>}}`, and a breach rolls every member back. A target that
is in a running release cannot be rolled out on its own.

```json
{
  "id": "flyer-triage-r7", "kind": "release",
  "members": [
    {"kind": "function", "target": "fns/publisher", "stable": "publisher-00006", "candidate": "publisher-00007"},
    {"kind": "ruleset", "target": "default", "stable": "rs-758e378ff4ea", "candidate": "rs-14e8c56860f8"}
  ],
  "strategy": {"steps": [{"mirror": true, "hold": "10m"}, {"weight": 25, "hold": "10m"}]}
}
```

### Waves

A large release can roll out in **waves**: give members a `wave` number and
the strategy runs for the lowest wave first. The next wave starts from the
first step only once the previous one is promoted, and every earlier wave
stays on its candidate. Members marked `critical` go after every other wave,
whatever their `wave`. A breach in any wave rolls back every member,
including waves already promoted, because a release is one change. Checks
keep running while a later wave sits at 0 percent, since earlier waves are
already serving.

```json
{
  "id": "r8", "kind": "release",
  "members": [
    {"kind": "function", "target": "fns/thumbnails", "stable": "t-00003", "candidate": "t-00004"},
    {"kind": "function", "target": "fns/search", "stable": "s-00011", "candidate": "s-00012", "wave": 1},
    {"kind": "function", "target": "fns/billing", "stable": "b-00020", "candidate": "b-00021", "critical": true}
  ],
  "strategy": {"steps": [{"weight": 10, "hold": "10m"}, {"weight": 50, "hold": "10m"}]}
}
```

The status carries `wave`, the index of the wave in progress, and messages
read `wave 2/3 step 0: 10%`.

## Chosen cohorts

A step can name **cohorts** the candidate serves before, and on top of, its
percentage: internal tenants first, then early adopters, then everyone by
weight. A request is in a cohort when its `attribute` has one of `values`;
with no `attribute`, the cohort key itself (document key, subject or session
id) is matched. Cohorts add up: a later step keeps the cohorts of earlier
ones, so a tenant moved to the candidate stays there until promotion or
rollback.

```json
"steps": [
  {"cohorts": [{"name": "internal", "attribute": "data.orgId", "values": ["org-flyerbase"]}], "hold": "1h"},
  {"cohorts": [{"name": "early", "attribute": "data.orgId", "values": ["org-a", "org-b"]}], "hold": "1h"},
  {"weight": 25, "hold": "30m"}
]
```

Attribute names depend on the router:

| Kind | Attributes |
|---|---|
| `function` (dispatcher) and `agent` | a CloudEvents attribute or extension (`authid`, `subject`, `source`, `partitionkey`, ...), or `data.<path>` into the event's JSON data |
| `ruleset` | `subject.id`, `subject.type`, `subject.<property>`, `resource.<property>`, `context.<key>` |

Knative HTTP traffic is split by percent only, so a cohort-only step keeps a
function's HTTP traffic on stable (the candidate keeps its preview tag); event
deliveries through the dispatcher follow the cohorts.

## The rollouts service

`flyerbase-rollouts` hosts the engine for one project env:

- Rollout state lives in the JetStream KV bucket `FB_{PROJECT}_{ENV}_ROLLOUTS`,
  so a restart resumes every unfinished rollout where it was.
- For in-process targets (rulesets, event function splits, agents, sites,
  config) it writes a **release pointer** to the same bucket, under
  `ptr.{kind}.{target}`. Every replica that serves the target watches the
  pointer (`rollout.WatchPointers`) and applies it with its local router, so a
  release or a rollback is one KV write that all replicas see at once.
- With `-knative` it also patches Knative Service traffic for kind `function`, or
  the weights of an [HTTPRoute](#functions-in-two-places) if the target names one.
- With `-prometheus URL` it evaluates checks.
- Events go to `fb.{project}.{env}.deploy.{rollout}` on the
  `FB_{PROJECT}_{ENV}_DEPLOY` stream.

The rules engine follows pointers with `-rollouts-bucket` and
`-ruleset-name`; it can switch to any ruleset mounted as `-rules` or
`-candidate-rules`. The dispatcher follows function pointers with
`-rollouts-bucket`.

On GKE it runs from [`deploy/rollouts`](../deploy/rollouts) as one replica
(the loop is not leader-elected), synced by the `rollouts` Argo CD
application. To let it move a function's traffic, bind the
`flyerbase-rollouts-knative` ClusterRole in that function's namespace (the
example is in `rbac.yaml`; the env chart does this for its namespace with
`rollouts.bindRole`). It evaluates checks against the Prometheus in
[`deploy/observability/prometheus`](../deploy/observability/prometheus),
synced by the `prometheus` application. That Prometheus scrapes every pod
annotated `prometheus.io/scrape: "true"` on its `prometheus.io/port`, which
the env chart sets on each service. It adds `namespace`, `service`, `project`
and `env` labels, and it also scrapes Knative's queue-proxy with `function`
and `revision` labels. It keeps two days of samples. Checks to start from:

```promql
# Rules canary: share of shadow evaluations that disagreed.
sum(rate(flyerbase_rules_shadow_evaluations_total{candidate="{{candidate}}",diverged="true"}[5m]))
  / sum(rate(flyerbase_rules_shadow_evaluations_total{candidate="{{candidate}}"}[5m]))

# Event function split: the candidate's failed deliveries.
sum(rate(flyerbase_dispatch_deliveries_total{target="candidate",outcome!="delivered"}[5m]))
  / sum(rate(flyerbase_dispatch_deliveries_total{target="candidate"}[5m]))
```

An operator reaches the API with
`kubectl -n rollouts port-forward deploy/rollouts 8282:8283`.

### API and CLI

```sh
flyerbase rollout start -f spec.json
flyerbase rollout list
flyerbase rollout status rules-2
flyerbase rollout resume rules-2
flyerbase rollout abort rules-2 divergence looked wrong
```

The CLI talks to `POST/GET /v1/rollouts`, `GET /v1/rollouts/{id}` and
`POST /v1/rollouts/{id}/resume|abort` (`-server`, or
`$FLYERBASE_ROLLOUTS_URL`). Specs use duration strings:

```json
{
  "id": "rules-2", "kind": "ruleset", "target": "default",
  "stable": "rs-758e378ff4ea", "candidate": "rs-14e8c56860f8",
  "strategy": {
    "interval": "30s",
    "steps": [{"mirror": true, "pause": true}, {"weight": 10, "hold": "10m"}, {"weight": 50, "hold": "10m"}],
    "checks": [{"name": "divergence", "query": "...", "max": 0.001}]
  }
}
```

### Who may start a rollout

The service listens at two addresses:

- `-operator-addr` (`127.0.0.1:8283`) trusts every caller. Only a process in the pod gets
  to it, and `kubectl port-forward`, so the check is who may use that in the namespace
  `rollouts`. Don't let it listen anywhere else.
- `-addr` (`:8282`, the Service's port 80) wants a deploy token of the Auth API at
  `-issuer` in each request. Without `-issuer` it refuses all of them.

A CI job gets such a token for its own identity, with no key stored in CI. The Auth API's
config [names the job and what it may do](auth-api.md#a-credential-that-can-only-deploy):

| In `allow` | The job may move |
|---|---|
| `rollout:function/shop/checkout` | the Knative Service `checkout` in the namespace `shop` |
| `rollout:function/shop/*` | each function in that namespace |
| `rollout:function/httproute/shop/checkout` | the weights of that `HTTPRoute`, and `rollout:function/*` moves these too |
| `rollout:ruleset/default` | the ruleset `default` |

The other kinds are `agent`, `site` and `config`. A release needs the right to each of its
members. The job sees, resumes and aborts the rollouts of its own targets, whoever started
them, and others are `404 Not Found` to it.

```yaml
permissions:
  id-token: write
steps:
  - run: >
      flyerbase rollout -server https://rollouts.example.com -auth-url https://api.example.com/auth
      -project acme -env prod start -f spec.json
```

Such a job needs a way to the service. Put a route to the Service's port 80 on your gateway,
and never one to port 8283. A check's query runs in your Prometheus, and the message of a
check that failed has the value in it. So a job that may start a rollout can learn numbers
from there.

Events of a rollout name the credential that started, resumed or aborted it last as
`authid`, and the job's run as `operator`. An operator's have neither, and no
one is named when a check rolls back.

## Routers

A router applies `Traffic{Stable, Candidate, Weight, Mirror}` to one kind of
artifact and must be idempotent. Weight 100 means the candidate is now stable.
Weight 0 without mirror is a rollback.

In-process routers (rules engine, dispatcher, agent runtime) pick a revision
per request with `Traffic.Pick(rolloutID, key)`. Keys are sticky: once a
document, user or session lands on the candidate it stays there as the weight
grows, so per-document ordering and agent session pinning hold. The agent
router is described in [Agents](agents.md#prompt-and-model-changes).

### Rulesets

`rules.Router` stages the candidate ruleset in the rules engine: shadow
evaluation with `decision.v1.diverged` events, then a canary cohort of
subjects. See [rules](rules.md#shadow-and-canary-rulesets). Check on the
divergence rate:

```promql
sum(rate(flyerbase_rules_shadow_evaluations_total{candidate="{{candidate}}",diverged="true"}[5m]))
  / sum(rate(flyerbase_rules_shadow_evaluations_total{candidate="{{candidate}}"}[5m]))
```

### Functions on Knative

`knative.Router` patches the Knative Service named by the rollout target
(`namespace/service`). Both revisions are pinned by name, the stable one is
tagged `current` and the candidate `candidate`, so the candidate always has a
preview URL (`candidate-{service}.{namespace}.{domain}`), even at 0 percent.
Promotion pins the candidate at 100 percent.

Because revisions are pinned, a new build never takes traffic on its own: the
deploy step creates the revision, and a rollout moves traffic to it. Knative
cannot mirror requests, so a mirrored step only keeps the preview tag; event
functions get mirrored deliveries from the dispatcher (below). Knative's
request metrics are moving from OpenCensus to OpenTelemetry names, so check
the metric and label names of your Knative version when writing checks.

### Functions in two places

`httproute.Router` moves an HTTP function between two backends of a Gateway API
`HTTPRoute`, such as Cloud Functions and Flyerbase. The target is
`httproute/{namespace}/{name}`, and the revisions are the names of the two
`backendRefs`. Each rule that has both gets their weights. The router changes nothing
else, and a mirrored step sends the candidate nothing.
[Split an HTTP function](migrating-from-firebase.md#split-an-http-function) has a
route, a rollout and its error check, which are tested together in a real Envoy.

- The service needs the `flyerbase-rollouts-routes` ClusterRole in the route's
  namespace: `rollouts.bindRoutes` in the env chart. It is off by default, because
  whoever may change a route can send its traffic anywhere.
- Envoy counts requests for each side only if each `backendRef` has a filter of its own.
  The clusters are then `httproute/{namespace}/{name}/rule/{n}/backend/{0 or 1}`.
- If Argo CD syncs the route, let it ignore the weights, or it puts the old ones back:

  ```yaml
  ignoreDifferences:
    - group: gateway.networking.k8s.io
      kind: HTTPRoute
      jqPathExpressions: [".spec.rules[].backendRefs[].weight"]
  syncPolicy:
    syncOptions: [RespectIgnoreDifferences=true]
  ```

### Event functions in the dispatcher

An event function needs both routers, so use
`rollout.Chain(knative.Router{...}, dispatch.Router{...})`.
`dispatch.Router` installs a split on every trigger that delivers to the
function (`dispatch.KnativeResolver` finds them by URL host):

- Each event goes to the revision its partition key picks (the document path
  for documents, `bucket/name` for objects), so one document's events never
  straddle two revisions. This is the ordering caveat in spec section 12.
- With mirror, events delivered to stable are also sent to the candidate's
  tagged URL with the `ce-flyerbasedryrun: true` header, once per event. The
  function records its writes instead of making them and answers with them
  ([dry run](functions.md#dry-run)). Shadow failures never retry or
  dead-letter.
- Each mirrored event also goes to stable as a dry run (it only reads), and
  the two answers are compared as sets of writes and of
  [calls to other services](functions.md#dry-run). The result is counted in
  `flyerbase_dispatch_shadow_comparisons_total{trigger, result}`: `match`,
  `differ`, `unsupported` (an answer is not a dry-run result, for example a
  function built before the SDKs supported it) or `failed`. A `differ` is
  logged with both write lists.
- Promotion or rollback removes the split; the trigger's own URL serves again.

`flyerbase_dispatch_deliveries_total{trigger, target, outcome}` has `target`
`stable`, `candidate` or `shadow` during a rollout, for error-rate checks:

```promql
sum(rate(flyerbase_dispatch_deliveries_total{target=~"candidate|shadow",outcome!="delivered"}[5m]))
  / sum(rate(flyerbase_dispatch_deliveries_total{target=~"candidate|shadow"}[5m]))
```

And to hold a candidate that would write something different from stable:

```promql
sum(rate(flyerbase_dispatch_shadow_comparisons_total{result="differ"}[5m]))
  / sum(rate(flyerbase_dispatch_shadow_comparisons_total{result=~"match|differ"}[5m]))
```

A difference is expected when the change is meant to write something new, so
use this check for refactors and dependency bumps, not for features.

### Replaying recorded events

A mirrored step needs live traffic. To see what a candidate would do with
traffic the log already holds, replay a slice of it against both revisions
as dry runs:

```sh
flyerbase replay -document 'events/{id}' -project demo -env dev \
  -stable http://current-publisher.fns.svc.cluster.local \
  -candidate http://candidate-publisher.fns.svc.cluster.local \
  -from-time 2026-12-18T00:00:00Z -limit 200 -markdown
```

Name the events with `-document` (a document trigger in the project env),
`-triggers` and `-trigger` (a trigger from the dispatcher's
`flyerbase-triggers` config), or `-stream` and `-filter`. Each event goes to
both URLs with `ce-flyerbasedryrun: true`, and the answers are compared the
same way as a mirrored step's (`match`, `differ`, `unsupported`, `failed`).
A replay writes nothing. To correct what a bad revision already wrote, use
[`flyerbase repair`](repair.md).
The replay stops at the last event that was in the stream when it started.
With `-from-archive` it reads the [log archive](archive.md) instead, so it
can replay events the stream's retention has already dropped; it takes the
same `-s3-*` and `-archive-prefix` flags as `flyerbase-data`, and the slice
ends where the archive does.
`-markdown` prints a pull request comment that starts with
`<!-- flyerbase-preview-replay -->`, `-json` the full report, and
`-fail-on-diff` exits 3 when any event did not match. This is the replay step
of preview environments per pull request (issue #92).

### Preview environments

A pull request's preview runs its version of each changed function next to
the deployed one, without taking any production events or traffic, so it
can be replayed against before anything is rolled out (issue #92):

```sh
git diff --name-only "$BASE"...HEAD > changed.txt
flyerbase preview plan -pr 42 -sha "$(git rev-parse HEAD)" \
  -repo https://github.com/ns-consult/flyerbase -changed changed.txt \
  examples/flyer-triage/functions/publisher/function.yaml | kubectl apply -f -
```

For each Function in the manifests that is built from `-repo` and whose
`source.path` holds a changed file, the plan is a copy named `{name}-pr{N}`:

- built from the pull request's head commit (`source.revision`);
- with no trigger, so the dispatcher never delivers to it;
- cluster-local like every function, with `minScale: 0` and `maxScale: 1`;
- labelled `flyerbase.dev/preview=pr-N` and `flyerbase.dev/preview-of`. Only
  `flyerbase.dev/` labels carry over, so a GitOps tool does not treat the
  copy as part of its app and prune it.

`-o json` prints the plan instead: for each preview the stable and preview
URLs and the stable Function's trigger (`fn-{name}`), which are the
arguments of `flyerbase replay -triggers ... -trigger ... -stable ...
-candidate ...`. Tear the preview down with
`kubectl delete fn -A -l flyerbase.dev/preview=pr-42`. Rulesets get their own
per pull request check from the [rules-diff workflow](rules.md#replay-diff).

In CI, the `e2e` workflow runs this on the kind cluster after the flyer
triage demo (`make preview`, [`hack/preview.sh`](../hack/preview.sh)): it
plans previews of the functions in
[`hack/preview/functions.yaml`](../hack/preview/functions.yaml) that the pull
request touches, builds them from the source archives the e2e source server
serves (`-archive`), replays the demo's recorded events against each preview
and its stable Function, posts the report as one pull request comment, and
deletes the preview. The comment reports differences and doesn't fail the
check; a difference is expected when a change means to write something new.

## Events

| Type | When |
|---|---|
| `dev.flyerbase.rollout.v1.progressed` | A step starts |
| `dev.flyerbase.revision.v1.promoted` | The candidate takes all traffic |
| `dev.flyerbase.revision.v1.rolledBack` | A check failed or someone aborted |

The event subject is the rollout id. Data carries kind, target, both
revisions, phase, step, weight and message.

## Failure handling

- A check that breaches more than `failureLimit` times in a row rolls back.
- A metrics backend error holds the current step; it is not evidence against
  the candidate.
- A router error leaves the status unchanged, so the step is retried.
