# ADR-0006: Triggers run on a thin JetStream dispatcher, functions on Knative Serving

| | |
|---|---|
| Status | Accepted |
| Date | 2026-12-17 |
| Deciders | Nick Stoddart (standing approval to act on spike recommendations); evidence from spike #9 |
| Issue | #9 |

## Context

Open decision 4 in the [spec](../architecture/spec.md#16-decisions): route commit
log events to functions through Knative Eventing with the NATS JetStream broker,
or through a small dispatcher that binds JetStream consumers to function URLs.
The spec recommended Knative Eventing, provided the NATS broker held up under
failure. [Spike #9](../../spikes/triggers/README.md) ran both paths side by side
against the real commit log writer, with the same functions in Go, TypeScript and
Python.

Both paths survived every fault (function errors and crashes, data-plane pod
kills, stream and consumer leader changes, a NATS server kill) with no lost
events and the same retry timings. They differed in fit:

- The Knative NATS broker reads only its own stream. Feeding it the commit log
  needs a copy hop through its ingress or an out-of-band stream source, and
  stores every event twice.
- Every broker trigger reads every broker event and filters in the filter pod.
  The dispatcher gives each trigger a consumer whose NATS subject filter is the
  compiled path pattern, which is what the subject design in
  [events.md](../events.md) was built for.
- The broker terminates a first-attempt 4xx without calling the dead letter sink,
  so the event is lost. The spec requires inspectable, redrivable failures.
- p50 latency was 2 to 3 ms on the dispatcher against 5 to 6 ms on the broker,
  with one small deployment against seven.

## Decision

Event triggers are delivered by a **Flyerbase dispatcher**: one durable JetStream
pull consumer per trigger on the source stream, filtered by subject, delivering
CloudEvents 1.0 in HTTP binary mode to the function's Knative Service. The
dispatcher retries 5xx, 408, 429 and timeouts with backoff, honours
`Retry-After` up to a cap, dead-letters other 4xx at once and exhausted retries
to a dead letter stream with the reason and source sequence, enforces the hop
limit, and is scaled on consumer lag by KEDA.

Functions stay Knative Services (scale to zero, revisions, traffic splitting).
The `Function` controller (#18) compiles a trigger into a dispatcher consumer
instead of a Knative `Trigger`. Knative Eventing core stays installable for users
who want Knative sources and sinks, but nothing in the platform depends on it.

## Alternatives considered

- **Knative Eventing with the NATS JetStream broker** (eventing-natss). Works and
  recovers well from NATS failover, and gives `Trigger` and `EventPolicy` for
  free. Lost on the commit-log fit, per-trigger filtering cost, the dropped 4xx,
  a lease-bound 12 s stall when its single filter pod restarts, and having to
  build it from source.
- **Knative Eventing with the Kafka broker.** The mature Knative data plane, but
  it would put a second log next to JetStream and contradict
  [ADR-0003](0003-nats-jetstream-backbone.md).

## Consequences

- We own about 400 lines of Go, including its failure behaviour. The spike found
  that default nats.go pull settings stall a trigger for up to 30 s after a
  consumer leader change; the dispatcher must use short pull expiry and
  heartbeats, and #18 should keep a step-down test.
- The `Function` controller owns authorization of who may trigger what, which
  `EventPolicy` would otherwise have done. Triggers are already constrained by the
  project's NATS account.
- Ordered delivery per trigger becomes possible (one in flight per consumer, or
  partitioned consumers by document key), which Knative's broker does not offer.
- Dead letters are a JetStream stream, so redrive is a replay, and `docs/dev.md`'s
  note about the trigger path can drop the NATS broker.
- The function contract (binary-mode CloudEvents, status codes, idempotency on
  `ce-id`, no reply events) is recorded in the spike README for #18.

## Reopen condition

Revisit if eventing-natss (or Knative Eventing generally) can consume an existing
JetStream stream with per-trigger subject filters and sends non-retriable
failures to the dead letter sink, or if the dispatcher grows past roughly 2,000
lines or needs features Knative already has, such as reply events or
`EventPolicy`-style sender authorization across namespaces.
