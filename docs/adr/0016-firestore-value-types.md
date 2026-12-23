# ADR-0016: Firestore value types as a type map beside plain JSON

| | |
|---|---|
| Status | Accepted |
| Date | 2026-12-23 |
| Deciders | Claude, under Nick's standing go-ahead for the Firestore compatibility epic |
| Issue | #317 |

## Context

Flyerbase documents are JSON. Firestore has values JSON can't tell apart: a
Timestamp, Bytes, a DocumentReference and a GeoPoint all arrive as strings or
maps, and a whole-valued double looks like an integer. An app moving through
the Firestore-compatible endpoint (epic #327) reads its data back through the
Firebase SDKs, which must get the same types they wrote, or `instanceof
Timestamp` and `.toDate()` break.

The spike (`spikes/firestore-compat`, PR #313) stored a sidecar field
`_fstypes` in each document, mapping value positions to types, and kept every
value in a queryable form. It worked with four SDKs, but the sidecar is visible
to rules, queries, the web SDK and functions as if it were data.

Constraints: values must stay queryable and indexable as they are today (the
query compiler orders JSON values, [projections](../projections.md)); Cedar
rules shape RFC 3339 strings into `datetime` by schema
([rules](../rules.md#entities)); the Firebase bridge already maps Firestore
values one way ([bridge](../../migrate/firebase-bridge/README.md)).

## Decision

**Keep data plain JSON in canonical encodings, and carry a type map beside it,
outside the data.**

- Canonical encodings, the ones the bridge uses, tightened so they sort right:
  a timestamp is a UTC RFC 3339 string with exactly six fraction digits
  (`2026-12-23T01:02:03.456789Z`, Firestore's precision); bytes are standard
  base64; a reference is the document path (`users/u1`); a geopoint is
  `{"latitude": n, "longitude": n}`.
- The type map names the type of every value that is not plain JSON:
  `{"createdAt": "timestamp", "owner": "reference", "tags.0": "timestamp"}`.
  Keys are field paths in the [field path syntax](../data-api.md) (#320), with
  array positions as numeric segments. Types are `timestamp`, `bytes`,
  `reference`, `geopoint` and `double`. A value with no entry is plain JSON.
- The map travels as `types` everywhere a document does: on writes (single,
  batch, merge), in `document.v1.*` event data next to `new` and `old`, in a
  `types jsonb` column of the projection, and on documents and realtime changes
  the Data API returns. It is never part of `data`, so rules, queries, indexes
  and code that ignore it see exactly what they see today.
- Writes keep the map in step with the data: a masked update or merge replaces
  the entries under the paths it writes, a field transform sets its own
  (`serverTimestamp` gives `timestamp`), and a delete of a field drops its
  entries. The Data API checks that every entry points at a value of the right
  shape.

## Alternatives considered

- **The spike's sidecar field in the data.** Simplest, already working, but
  every consumer sees `_fstypes` as data: rules schemas, `select`, the web SDK,
  functions, exports. It would leak forever.
- **Tagged values inside the data** (`{"$timestamp": "..."}`, as MongoDB's
  Extended JSON). Self-describing, but a tagged value is a map, so filters,
  ordering, indexes and Cedar shaping of plain fields all break or need a
  second code path.
- **Typed columns or a typed binary format in the projection.** Postgres could
  hold `timestamptz` per field, but documents are schemaless, so this means
  one column per value or a custom encoding, and the commit log, archive and
  events stay JSON anyway.

## Consequences

- The compat service stops converting types itself: it sends and reads `types`.
- Firestore's ordering across types (null, bool, number, timestamp, string,
  bytes, reference, geopoint, array, map) is not reproduced: a timestamp and a
  string compare as strings. Within one type, ordering and equality match,
  which is what real queries use. Mixed-type fields are rare; the conformance
  suite (#325) will show whether it matters.
- Integers above 2^53 must be decoded as exact numbers end to end (Go
  `json.Number`, JS `BigInt` where the SDK uses it); the Data API already keeps
  numbers as JSON, and JSONB stores them exactly.
- Work: an event schema change (new optional `types`, a new golden), the
  projection column with a migration like the time columns (#316), the Data API
  write paths and responses, realtime changes, the web SDK (expose types, and
  convert Timestamp, Bytes, references and GeoPoint on request), the Firestore
  adapter in `sdk/web-firestore`, and the bridge, which can then round-trip
  types instead of flattening them.

## Reopen condition

Reopen if the conformance suite (#325) fails tests because of cross-type
ordering in a way apps hit, or if keeping the map in step on writes costs more
than 10% of write latency in the commit path benchmark.
