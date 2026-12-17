# ADR-0010: Build a thin sync protocol over the commit log

| | |
|---|---|
| Status | Accepted |
| Date | 2026-12-17 |
| Deciders | Nick Stoddart (standing approval to act on the spec's recommendations) |
| Issue | #68 |

## Context

Open decision 8 in the [spec](../architecture/spec.md#16-decisions): build the
realtime and offline sync protocol, or adopt an open source sync engine for
Postgres. The spec warned that adopting one could pull the design back toward
store-first. The requirements from
[section 7](../architecture/spec.md#realtime-and-offline) are:

1. A listener's snapshot and its stream of changes line up at a log sequence.
2. The resume token is the log sequence, so clients resume across gateways and
   projection generations.
3. Every change is filtered by the query and by the Cedar rules, re-checked when
   the ruleset or token changes.
4. Writes go through the Data API and the commit log, never straight to a store.

The candidate checked was [Electric](https://github.com/electric-sql/electric),
an Apache 2.0 read-path sync engine for Postgres, listed as beta. It streams
"shapes" from Postgres logical replication. Other engines (PowerSync, Zero) were
not checked in detail for this record; their licences and status are unverified.

## Decision

**Build** a thin protocol in a stateless realtime gateway
(#65): snapshot from the
projection at a known applied sequence, then changes read straight from the
JetStream commit log after it, matched against the query and the authorization
filter. Server-sent events first, WebSocket next. The client SDK keeps a local
cache and a pending-write queue and writes through the Data API with version
preconditions.

## Alternatives considered

- **Adopt Electric.** Mature shape streaming and client libraries. It sources
  changes from Postgres replication, so the resume token would be a Postgres log
  position that changes with every projection generation, breaking requirement 2.
  Its authorization model is a proxy in front of shapes, so Cedar filtering would
  sit outside it. It also makes Postgres, not the log, the thing clients follow.
- **Knative Eventing or NATS directly to clients.** No snapshot alignment and no
  per-change authorization; exposing the log to browsers is not acceptable.

## Consequences

- The gateway is small because the log already gives ordering, retention and
  replay; the hard parts are query matching and authorization filtering, which
  reuse the query compiler and the rules plan.
- Client SDK work (cache, queue, conflict surfacing) is ours, in phase 2's web SDK.
- Projection generations switch without affecting listeners.

## Reopen condition

Revisit if the web SDK's offline cache and pending-write queue grow past what a
small team can maintain, or if an open source engine gains a pluggable change
source that can follow a JetStream stream with its own sequence as the cursor.
