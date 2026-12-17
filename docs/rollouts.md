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

## Routers

A router applies `Traffic{Stable, Candidate, Weight, Mirror}` to one kind of
artifact and must be idempotent. Weight 100 means the candidate is now stable.
Weight 0 without mirror is a rollback.

In-process routers (rules engine, dispatcher, agent runtime) pick a revision
per request with `Traffic.Pick(rolloutID, key)`. Keys are sticky: once a
document, user or session lands on the candidate it stays there as the weight
grows, so per-document ordering and agent session pinning hold.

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
  function SDK must stub side effects when it sees it. Shadow failures never
  retry or dead-letter.
- Promotion or rollback removes the split; the trigger's own URL serves again.

`flyerbase_dispatch_deliveries_total{trigger, target, outcome}` has `target`
`stable`, `candidate` or `shadow` during a rollout, for error-rate checks:

```promql
sum(rate(flyerbase_dispatch_deliveries_total{target=~"candidate|shadow",outcome!="delivered"}[5m]))
  / sum(rate(flyerbase_dispatch_deliveries_total{target=~"candidate|shadow"}[5m]))
```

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
