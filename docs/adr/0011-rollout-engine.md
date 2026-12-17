# ADR-0011: One Flyerbase rollout engine for every artifact kind

| | |
|---|---|
| Status | Accepted |
| Date | 2026-12-17 |
| Deciders | Safe change track, under Nick's standing approval to act on recommendations (2026-12-17) |
| Issue | #24 (epic), spec open decision 9 |

## Context

Safe change is Flyerbase's main difference from Firebase (spec section 4):
every artifact is an immutable revision that can be shadowed, canaried,
promoted and rolled back. Spec section 12 lists the artifacts: HTTP and event
functions (Knative revisions), rulesets (pointer in the rules engine), sites,
flags, data projections, and, in `agents.md`, agent revisions with sessions
pinned to the revision they started on. Open decision 9 asked which
controller drives Knative services: Knative's own gradual rollout, Flagger,
or a small Flyerbase controller.

What we checked (December 2026):

- **Flagger** (Flux, CNCF Graduated) has a Knative provider that rewrites a
  Knative Service's `spec.traffic` between a primary and canary revision. It
  only splits per HTTP request and only understands Kubernetes workloads.
- **Argo Rollouts** (CNCF Graduated) has no Knative traffic router. Its plugin
  system is alpha and has routers for Gateway API, Contour and OpenShift.
- **Knative gradual rollout** moves traffic on a timer with no analysis.

None of them can roll out a ruleset (a pointer inside our rules engine), split
event deliveries by document key (the ordering caveat in spec section 12),
or pin agent sessions to a revision. Those are the parts that matter most.

## Decision

- **One small engine, `internal/rollout`.** A rollout moves a target from a
  stable to a candidate revision through steps (weight, mirror, hold, pause),
  evaluates metric checks at every interval, and promotes or rolls back. It
  emits `revision.v1.promoted`, `revision.v1.rolledBack` and
  `rollout.v1.progressed` events, so the log is the audit trail.
- **Routers per artifact kind** apply the split: the rules engine's candidate
  pointer, a Knative Service traffic block, the dispatcher's per-key split, the
  agent runtime's session pinning. The engine does not know what a revision is.
- **Cohorts are sticky keys.** `Traffic.Pick(rollout, key)` hashes a document
  key, subject or session id, and a key that reaches the candidate stays there
  as the weight grows. This resolves the per-document ordering caveat and gives
  agent session pinning for free.
- **Checks are PromQL** against Prometheus (CNCF Graduated), with `max`/`min`
  thresholds and a consecutive-failure limit. A metrics outage holds a step
  rather than failing it; `requireData` opts into failing on silence.
- **Argo Rollouts stays the choice for platform Deployments** (Helm-installed
  services), as spec section 12 says. Flags use OpenFeature with flagd.

## Consequences

- One mental model and one event stream across rules, functions and agents.
- We own a few hundred lines of state machine plus one router per kind.
- Flagger users get no reuse; we may still emit Flagger-compatible metrics.

## Reopen condition

Revisit if Flagger or Argo Rollouts gains pluggable, non-HTTP routing (custom
in-process targets with keyed cohorts), or if keeping our Knative router in
step with Knative releases costs more than adopting Flagger for functions.
