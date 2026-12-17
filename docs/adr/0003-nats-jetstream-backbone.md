# ADR-0003: NATS JetStream is the event backbone

| | |
|---|---|
| Status | Accepted |
| Date | 2026-12-17 |
| Deciders | Nick Stoddart |
| Issue | #6, validated by #8 |

## Context

The log-first decision ([ADR-0002](0002-log-first-persistence.md)) needs a durable,
ordered, replayable log with per-subject concurrency control, light enough to run
on a laptop and in every project environment
([spec section 6](../architecture/spec.md#6-event-model)).

## Decision

Use **NATS JetStream** (CNCF Graduated) as the event backbone. Events use the
CloudEvents envelope. Commits use JetStream's expected-last-sequence-per-subject
check for optimistic concurrency. Project environments are isolated with NATS
accounts. Long-term history is archived to object storage.

## Alternatives considered

- **Kafka through Strimzi.** Tiered storage today and diskless topics coming,
  which suit very long retention. Heavier to operate, no per-key optimistic
  concurrency, and too heavy for the single-binary local experience.

## Consequences

- One small server covers the log, request-reply, key-value and object needs, so
  local and CI clusters stay light.
- Hot-tier retention is bounded by disk; long history relies on the object-storage
  archive.
- Knative Eventing's NATS broker is less mature than its Kafka broker; the trigger
  spike (#9) tests it under failure, with a thin dispatcher as the fallback.

## Reopen condition

Reopen if long retention in the hot tier turns out to matter more than operational
weight, or if the commit-path spike (#8) shows JetStream cannot meet the latency
or failover bar in [ADR-0002](0002-log-first-persistence.md).
