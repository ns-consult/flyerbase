# ADR-0009: The primary projection is PostgreSQL JSONB

| | |
|---|---|
| Status | Accepted |
| Date | 2026-12-17 |
| Deciders | Nick Stoddart (standing approval to act on the spec's recommendations) |
| Issue | #68 |

## Context

Open decision 6 in the [spec](../architecture/spec.md#16-decisions): which store
holds the primary projection that serves queries, transactions' reads and rules
lookups. The log is the source of truth ([ADR-0002](0002-log-first-persistence.md)),
so the projection is disposable and can be swapped by building a new generation.
Phase 1 already ships a Postgres projection with generation tables
(`internal/projection`, PR #48). Phase 2 (#23) adds queries, composite indexes
and rules-as-filters on top of it, so the store has to be settled first.

## Decision

The primary projection is **plain PostgreSQL with documents in a JSONB column**,
run by CloudNativePG. One table per generation holds `path`, `collection`,
`data`, `seq` and `deleted`; a view points at the live generation.

- Firestore-style queries compile to SQL over JSONB expressions with a
  Firestore-style value ordering (#61).
- A GIN index on `data` covers equality and containment; declared composite
  indexes become btree expression indexes per generation (#62).
- Cedar residuals compile to the same predicates (#63).

## Alternatives considered

- **DocumentDB extension on PostgreSQL.** Gives a Mongo wire endpoint and BSON
  operators. It is a heavier extension that CloudNativePG's standard images do not
  carry, and Flyerbase's query surface is Firestore's, not Mongo's. Kept as the
  optional Mongo-compatible projection in the spec, not the primary one.
- **Typed columns per collection.** Faster for known schemas, but schema changes
  would need a rebuild and collections without a schema would need a fallback
  anyway. Generations make this possible later, per collection.
- **An object-native engine such as SlateDB.** Matches the storage and compute
  goal best but has no SQL planner, so queries, indexes and filter translation
  would all be ours. Deferred to the object-native projection in phase 6.

## Consequences

- One operator (CloudNativePG) and one backup story (WAL and base backups to
  object storage) for every projection.
- JSONB expression indexes are less compact than typed columns; large collections
  pay in index size.
- Query translation and Cedar residual translation target one SQL dialect, which
  keeps both small.

## Reopen condition

Revisit if a query benchmark on 10 million documents shows p99 above 50 ms for
indexed single-collection queries on JSONB that typed columns would meet, or if
users ask for the Mongo wire protocol often enough to make DocumentDB primary.
