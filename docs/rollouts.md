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
