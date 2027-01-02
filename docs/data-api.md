# Data API

The Data API reads and writes documents, runs queries, and commits batches and
transactions. Code lives in
[`internal/dataapi`](../internal/dataapi) and
[`cmd/flyerbase-data`](../cmd/flyerbase-data). Realtime listeners are served by the
[realtime gateway](realtime.md).

## Protocol

The API is HTTP with JSON bodies. That works from every language and from curl,
and Envoy Gateway can route it and verify tokens without extra plugins. A gRPC or
Connect surface can be added alongside it once the SDKs need streaming. Realtime
listeners use the [realtime gateway](realtime.md), not this API.

| Method | Path | Meaning |
|---|---|---|
| `GET` | `/v1/documents/{path}?minVersion=N` | Read. With `minVersion`, the read waits until the projection has reached that version, which gives read-your-writes. With `consistency=strong`, it waits until the projection has applied every write committed before the read, through any replica. With `missing=rules` and imported Firestore rules, a missing document is a 403 for a caller whom the rules don't let read it. |
| `POST` | `/v1/documents/{collection}/{id}` | Create. Returns 409 if the document already exists. |
| `PUT` | `/v1/documents/{path}` | Set: replace the document, or create it. |
| `PATCH` | `/v1/documents/{path}?updateMask=a,b` | Update the listed fields. A field that is in the mask but missing from the body is removed. A field inside a map may be in its map in the body (`{"a": {"b": 1}}`) or under its path, as in the mask (`{"a.b": 1}`). |
| `DELETE` | `/v1/documents/{path}` | Delete. |
| `POST` | `/v1/query` | Structured query over one collection; see [Queries](#queries). |
| `POST` | `/v1/batch` | Up to 500 writes, all or none; see [Batches and transactions](#batches-and-transactions). |
| `POST` | `/v1/transactions/commit` | Writes plus the versions of the documents, and the queries, that they were based on. |

Writes return `{path, version, eventId, rulesetRevision}` and an `ETag`. Send
`If-Match: <version>` to write only if the document is still at that version.
`If-Match: 0` means the document must not exist yet.

A write that leaves the document's fields and their types as they were is
checked like any other, but adds no event: triggers don't run, listeners hear
nothing, and the answer has the document's current `version` and `eventId`.

| Status | When |
|---|---|
| 400 | The path is not a document path, the body is not JSON, or the document does not fit its collection's schema |
| 401 | The bearer token is invalid: bad signature, wrong issuer or audience, or expired |
| 403 | The rules deny the request, or no rules cover the collection |
| 404 | The document does not exist. For a batch that deletes documents that aren't there, `missing` lists them |
| 409 | Version conflict: a document isn't at the version that the request asked for, with `If-Match`, `ifVersion`, a create or a transaction's `reads`. The body names it: `{"error", "path", "version"}`, with the document's version in the log. If the server can't tell which document moved, which is rare, only `error` is there |
| 503 | `minVersion`, or the log head for `consistency=strong`, was not reached in time |
| 503 + `Retry-After` | The projection database is unavailable, for example hibernated and waking ([#184](https://github.com/ns-consult/flyerbase/issues/184)); retry after the given seconds |
| 503 + `Retry-After: 1` | A write without a precondition did not commit: concurrent writes kept moving its document until the request ran out of time. Or another write to the same document could not be replicated for a while. Or the commit log had no leader to take it. Safe to retry |
| 504 + `"outcome": "unknown"` | A write may or may not have committed: its acknowledgement was lost and the check after it failed too. Read the document back before retrying a write that is not idempotent (an `If-Match` write is safe to retry: it gets 409 if the first one landed) |
| 504 | The request timed out |

### The contract

[`docs/schemas/openapi/data-api.openapi.json`](schemas/openapi/data-api.openapi.json)
is the Data API as OpenAPI 3.1: every route, the statuses each can return, the
required response headers (`ETag`, `WWW-Authenticate`), and the request and
response bodies as JSON Schema 2020-12. The document path is one parameter that
contains unescaped slashes, marked `x-flyerbase-slashes`.

The tests keep it honest. [`internal/openapi`](../internal/openapi) checks an
exchange against the document, and `openapitest.DataAPI(t, handler)` wraps the
handler in the Data API and flyer demo tests, so every request they make is
checked. The web SDK's integration tests are checked too: they run
`flyerbase-emulator -check-openapi`, and their last test fails if any exchange
did not match. A test fails when:

- the route or method is not declared;
- the status is not one the operation lists, or a required header is missing;
- a JSON response does not match its schema, which forbids fields it does not
  name;
- a request that does not match its schema gets anything but a 4xx. A request
  that matches may still be refused, for reasons a schema cannot say.

Change the document in the same pull request as the handler.

## What a document can't hold

A NUL character (`\u0000`) in a string, a field name or a path is a 400: the
projection is Postgres `jsonb`, which can't store one. So is a path that isn't
UTF-8, such as `posts/%FF`. In an event logged before the API refused it, the
projection has U+FFFD in its place.

## Sizes

| What | Limit |
|---|---|
| A document | 1 MiB (1,048,576 bytes), [counted as Firestore does](https://firebase.google.com/docs/firestore/storage-size): UTF-8 text without its JSON escapes, 8 bytes for a number |
| The body of a write to one document | 10 MiB of JSON |
| The body of a batch or transaction | 64 MiB of JSON, with up to 500 writes |
| What a transaction reads | 10,000 documents and 100 queries |
| The body of a query | 1 MiB of JSON |
| An event in the commit log | the NATS server's `max_payload`: 8 MiB in the values that come with Flyerbase |

What is larger gets a 400 at once that names the limit, and nothing is written.

An update's event holds the document before and after it. NATS starts out with
a `max_payload` of 1 MiB, with which a document above half of that can be
created but not updated. So if you run NATS with values of your own, set it to
8 MiB, the most that NATS advises:

```yaml
config:
  merge:
    max_payload: 8388608
```

NATS takes the new value without a restart. Two documents of 1 MiB fit in 8 MiB
of JSON, unless most of their characters are ones that JSON spells with
six, such as `<` and `&`.

## Large whole numbers

Whole numbers from -9223372036854775808 to 9223372036854775807 stay exact: in
documents, their events, transforms, queries, rules and listeners. `5.0` and
`1e3` come back as `5` and `1000`. A whole number beyond those limits, or one
with a fraction, is a double, and so is a value [typed](#batches-and-transactions)
`double`: it is rounded to about 16 digits. A number no double can hold, such as
`1e400`, is a 400. A document written before numbers stayed exact keeps the
rounded number it has.

JavaScript rounds whole numbers above 2^53 (9007199254740992) when it reads
JSON, and so the web SDK does too. An app in a browser that needs such a number
exactly, like an id from another system, should keep it as a string.

## Queries

`POST /v1/query` takes a Firestore-style structured query and reads it from the
live projection generation ([ADR-0009](adr/0009-projection-store-postgres-jsonb.md)).
The compiler is [`internal/query`](../internal/query).

```json
{
  "collection": "cities",
  "where": [
    {"field": "state", "op": "==", "value": "CA"},
    {"field": "meta.rank", "op": "<=", "value": 3}
  ],
  "orderBy": [{"field": "pop", "direction": "desc"}],
  "limit": 20,
  "startAfter": "<nextCursor from the previous page>",
  "minVersion": 1234
}
```

`"consistency": "strong"` makes the query wait until the projection has applied
every write committed before it, through any replica (it reads the log head
first). The reply is `{documents, readAt, nextCursor}`. `readAt` is the log sequence that
every returned document is consistent with; a realtime listener continues from
it. `nextCursor` is present when the page is full.

On a database with [several shards](scaling.md), the reply also has `positions`: the sequence of
each shard's log that the documents are consistent with. `readAt` is then the lowest of them times
the number of shards, which every shard has passed. As a `minVersion` it would wait for one shard
only, so give the next query `"minPositions": [...]` with these `positions` instead. It waits for
every shard, up to the same time as `minVersion`.

- **Collections** may be nested (`cities/sf/landmarks`). The query covers that
  collection only.
- **Collection groups.** Give `collectionGroup` instead of `collection` to query
  every collection whose last segment is that id, at any depth, as in
  Firestore: `{"collectionGroup": "landmarks"}` reads `cities/sf/landmarks`,
  `cities/la/landmarks` and a top-level `landmarks`. Composite
  indexes for group queries are declared with
  `"queryScope": "COLLECTION_GROUP"`; a collection scope index does not serve
  them, nor the other way round. Only an id that matches
  `[A-Za-z_][A-Za-z0-9_-]*` can have one. A document's rules are those of its
  top-level collection, so the rules are planned for each top-level collection
  in `-types` and the answers ORed, each limited to documents under that
  collection; documents under a collection without a type are left out. A
  realtime listener on a group follows every document change of the database
  and keeps the group's, so it costs more than one on a collection.
- **Fields** are dotted paths (`meta.rank`) in Firestore's field path syntax. A
  segment that is not an identifier (`[A-Za-z_][A-Za-z0-9_-]*`) is quoted with
  backticks, and a backtick or backslash inside it is escaped with a backslash:
  ``address.`zip code` `` reads `{"address": {"zip code": ...}}`, and `` `x.y` ``
  is a field named `x.y`, not `y` inside `x`. Any non-empty field name works this
  way, in filters, `orderBy`, cursors and `firestore.indexes.json`. The web SDK's
  `fieldPath("address", "zip code")` writes the quoting.
- **Operators**: `==`, `!=`, `<`, `<=`, `>`, `>=`, `in`, `not-in`,
  `array-contains`, `array-contains-any`. Lists for `in`, `not-in` and
  `array-contains-any` hold 1 to 30 values.
- **OR and AND.** The filters in `where` are ANDed. A composite filter
  `{"or": [...]}` or `{"and": [...]}` holds filters, nested to any depth:
  `{"or": [{"field": "state", "op": "==", "value": "CA"}, {"field": "pop", "op": ">", "value": 1000000}]}`.
  As in Firestore, the filters may make at most 30 disjunctions in disjunctive
  normal form (each `in` and `array-contains-any` value counts as one), each
  disjunction has at most one array operator, `not-in` cannot be combined with
  `or`, `in` or `array-contains-any`, and every disjunction that needs a
  composite index needs its own.
- **Document ids.** The field `__name__` (Firestore's `documentId()`) is the
  document path: `==`, `!=`, `<`, `<=`, `>`, `>=`, `in` and `not-in` compare it
  with document paths, and in a collection query a bare id stands for the
  document in that collection (`"sf"` is `cities/sf`). A collection group query
  needs full paths. Paths compare as strings in code point order, so within one
  collection that is id order. `orderBy` `__name__` must be the last order, so
  as in Firestore a field with an inequality filter must be ordered before it;
  it sets the direction of the path tie-break, and cursors carry no value for it.
- **Ordering** follows Firestore: by type first (null, boolean, number, string,
  array, object), then by value, with strings in code point order. A range filter
  only matches values of its operand's type. NaN orders before every other
  number, `==` and `!=` compare it with itself, and no range, `in` or
  `array-contains` matches it. JSON has no number for NaN and the infinities:
  a filter spells them as strings and says so in `types`, as in `{"field": "x",
  "op": "<", "value": "Infinity", "types": {"value": "double"}}` (`"value.0"`
  for the first of a list). `!=` and `not-in` skip documents
  where the field is missing or null, and a null in a `not-in` list makes the
  filter match nothing.
- **Order by** leaves out documents that lack the field. A string orders by its
  first 256 characters; strings alike that far, and arrays or objects over 128
  bytes, order by document path. Firestore does the same past 1500 bytes.
  Filters always compare whole values. Fields with an
  inequality filter that are not in `orderBy` are ordered after the explicit
  orders, by name and in the direction of the last one (ascending if there is
  none), as in Firestore. The document path breaks ties.
- **Limit** defaults to 100 and is at most 1000. The web SDK asks for page after
  page when a query has no limit, or one above 1000.
- **Cursors** (`startAt`, `startAfter`) are opaque tokens from `nextCursor`. Use
  one with the same `orderBy` it came from.

**Indexes.** Each projection generation has a GIN index on the document data,
which serves equality and `array-contains` filters without an order, and an index on the
collection. A query that orders by two fields, or combines an equality filter
with an order (including the implicit order of a range filter), needs a
**composite index**, as in Firestore. Declare them in the Firebase CLI's
`firestore.indexes.json` format and pass the file with `-indexes`:

```json
{
  "indexes": [
    {"collectionGroup": "cities", "queryScope": "COLLECTION", "fields": [
      {"fieldPath": "state", "order": "ASCENDING"},
      {"fieldPath": "pop", "order": "DESCENDING"}
    ]}
  ]
}
```

A query that needs an index that is not declared fails with 400 and names the
index to add, for example `cities (state ASCENDING, pop DESCENDING)`. One index
also serves the fully reversed order. Equality fields may come in any order.

**One field needs no declared index**, as in Firestore. A query that orders by one
field, or filters it by range, with no equality filter is always accepted. On a
collection group of 1,000 documents or more, the first such query has an index of that
field built in the background, and those after it read about as many documents as they
return, on every page. Firestore indexes every field at once instead, which every write
pays for. Until the index is there, the query reads the whole collection. On a million
small documents (Postgres 16, 4 cores), four pages of 50 took 2.7 s without the index and
5 ms with it, and 8.4 s and 5 ms over a collection group. An index took 3 to 5 seconds
to build.

- An index is kept: later generations get it too, and a restart doesn't lose it. The
  table `projection_single_indexes` lists them.
- A collection group has at most 50. A warning in the log names a query that wanted one
  more. It is served without an index.
- `fieldOverrides` in the index file leave fields out: a field whose entry has no
  `ASCENDING` or `DESCENDING` for a `queryScope` gets no index for it, and one that it
  has is dropped once the file is read. `"fieldPath": "*"` is for all other fields of the
  group. What has no effect here, such as `ttl`, is named in a warning at the start and
  by `flyerbase indexes check`.
- An index can't hold a document whose path and value come to more than about 2,600
  bytes together. Such a document is stored, and the index is dropped for good.

A batch of 100 writes of documents with 100 fields took 15 ms without such an index, 16
with one, 17 with 5 and 34 with 50. With 5 maps of 20 KiB in each document it took 219
ms, and 243 with an index on each map (`BenchmarkWriteSingleFieldIndexes`).

**Several indexes serve a query together**, as in Firestore, so a list with many
optional filters doesn't need an index for each combination. The declared indexes
serve a query if some of them, all of its collection group and scope,

- end in the query's orders, all as in the query or all reversed,
- have only fields that the query compares with `==` before those, and
- have each of these fields in at least one of them.

With `(team, due)`, `(owner, due)` and `(state, due)`, a query by `due` can filter on
any of the three fields, or on two or all of them. Each value of an `in` and each
alternative of an `or` is a query of its own here. The planner reads one of the
indexes in order, checks the other filters on each document, and stops at the limit.
Firestore jumps between the indexes instead. So where few of the documents that one
filter lets through pass the others, the query reads many to fill a page, and an
index with all of the fields is faster.

`flyerbase indexes check -indexes firestore.indexes.json queries.json` says, without
a database, which of an app's queries the declared indexes don't serve and what each
needs. `queries.json` has them as this API takes them, and values can be left out:

```json
[{"collection": "tasks", "where": [{"field": "team", "op": "=="}], "orderBy": [{"field": "due"}]}]
```

An index with a `vectorConfig` entry makes queries for the [nearest
vectors](#nearest-vectors) fast. `-allow-unindexed` turns the check off
for local development.

**Lists by a value in an array**, such as the documents of one scope, newest first, need
an index with an `arrayConfig` entry to stay fast on a large collection:

```json
{"collectionGroup": "posts", "queryScope": "COLLECTION", "fields": [
  {"fieldPath": "scopes", "arrayConfig": "CONTAINS"},
  {"fieldPath": "tenant", "order": "ASCENDING"},
  {"fieldPath": "t", "order": "DESCENDING"}
]}
```

It serves `array-contains` on `scopes` with `tenant ==` and an order by `t`, either way
round, with a range on `t` and with cursors. Leave `tenant` out for the same without that
filter. Such a page reads as many entries of the index as it returns documents, plus those
that another filter or a rule leaves out. The equality fields have to be just the query's:
indexes with an array don't serve a query together.

- A query without such an index isn't refused. Postgres then reads by `t` and skips other
  scopes, or reads all of the scope and sorts it, and so does one with
  `array-contains-any`, or with `or`.
- With orders in both directions (`t` descending, then `n` ascending), a later page starts
  at the first one's value and skips the ones before it that have the same value.
- The index's ordered fields make an ordinary index too, for queries without the array.
- Postgres can't index a document once for each element, so the index is a table of its
  own (`docs_g1_ixa_..._t`) that a trigger keeps up to date. It holds the values of the
  index's fields, and an [erasure](erasure.md) takes them out with the document.

Pages of 25 of a million small documents with six values in the array, on a machine with 4
cores (Postgres 16), as the slowest of four pages for each of three queries: with a tenant,
without one, and over the collection group.

| Scope | Only the ordered indexes | With the array |
| --- | --- | --- |
| In 0.4% of the documents, evenly spread | 5.6 to 11 ms | 3.9 to 8.9 ms |
| In a fifth of them, evenly spread | 1.6 to 3.0 ms | 2.9 to 4.5 ms |
| Only in the 5% that come last in the order | 241 to 423 ms | 2.9 to 5.1 ms |

Without the array, the last line grows with the collection. Each index took 1 to 1.5
minutes to build and 1.5 to 1.7 GB, which is about 300 bytes for each element.

What a batch of 100 updates takes with one such index (`BenchmarkWriteArrayIndex`):

| Elements in the array | No index | Index, its fields unchanged | One element changed | The order's field changed |
| --- | --- | --- | --- | --- |
| 10 | 4 ms | 5 ms | 14 ms | 22 ms |
| 100 | 15 ms | 17 ms | 63 ms | 144 ms |

So order by a field that seldom changes if the arrays are long.

**Changing the file** needs no restart. The Data API reads it again within seconds, or
about a minute after the chart's ConfigMap changed, and then builds what is new on every
generation, one index after the other, with `CREATE INDEX CONCURRENTLY`. Writes and reads
go on.

```sh
helm upgrade ... --set-file data.indexes=firestore.indexes.json
flyerbase indexes wait -pg "$FLYERBASE_PG_URL" -indexes firestore.indexes.json -timeout 1h
# now roll out the code that needs them

flyerbase indexes list -pg "$FLYERBASE_PG_URL"
# building 40%  tasks (team ASCENDING, due ASCENDING)
# ready         tasks (owner ASCENDING, due ASCENDING)
```

[`flyerbase deploy`](deploy.md) does the same for an app as a whole, with no connection to
Postgres.

- **While an index builds**, a query that needs it is accepted and reads the documents
  without it. The answer is the same, and slow on a large collection. Firestore refuses
  such a query instead. So wait before you roll out code that needs a new index.
- **`wait`** ends with success once every index of the file is ready, and with an error as
  soon as one has failed or when the time is up.
- **An index that can't be built** doesn't hold up the others. `list` says why it failed,
  and what is left of it is dropped. It is built again after a minute, then after two,
  four and so on, up to an hour. Reasons are a document whose values are too long for it,
  more than 10 fields (Postgres has at most 32 columns in an index), or a full disk.
- **An index that you take out of the file** is dropped after five minutes, on every
  generation and without a rebuild. Queries that need it are refused as soon as the file
  is read. To drop them all, leave a file with `{"indexes": []}`: without `-indexes`
  nothing is dropped.
- **Metric**: `flyerbase_projection_index` is 1 for each declared index of the live
  generation, with the labels `index` and `state` (`ready`, `building`, `failed`, `skipped`, or
  `removed` for one that is about to be dropped).
- `flyerbase projection switch` and `rebuild` wait for the indexes of the new generation
  before reads go to it, unless you give `-force`.

Each composite index is partial on its collection group (a generated
`collection_group` column, the last segment of the collection path), so a write
only maintains the indexes of its own group. With 300 indexes over 100 groups,
a batch of 100 writes to one collection took 9.5 ms instead of 420 ms
(`BenchmarkWriteManyIndexes`, Postgres 16, 4 cores). Indexes on one group all cost its
writes: a batch of 100 documents that are in every index took 5 ms without composite
indexes, 111 ms with 100, 203 with 200 and 565 with 400
(`BenchmarkWriteCompositesOnOneGroup`). On a group of a million documents an index took
6 seconds to build (`BenchmarkBuildComposites`). Generations made before
this get the column on startup (a one-time table rewrite under an exclusive
lock), and their older indexes over every collection are dropped once the
partial ones are built.

A Postgres index entry holds at most 2704 bytes, and a write that breaks that
limit would stop the projection. So index keys hold only what a value orders
by, a document path is at most 1024 bytes, and a write whose values together
are still too long for a declared index is refused with 400. Indexes from
before this are rebuilt in the background on startup.

**Authorization.** The query is intersected with what the rules allow, so a
caller does not restate the rules. The Data API asks the rules engine's plan
endpoint ([rules](rules.md#plans-rules-as-query-filters)) which documents of the
collection the caller may `list`, with the page size in `context.limit`
(Firebase's `request.query.limit`), and adds the answer to the SQL. A client that
reads a larger query in pages says so with `"whole": {"limit": 5000, "offset": 0}`: the
rules then see that limit, or none if it is left out, and the offset. A page can't be
longer than the whole.

```text
client filters AND (permit1 OR permit2 ...) AND NOT (forbid1 OR forbid2 ...)
```

With the sample rules, alice listing `posts` gets her own posts and published
ones, without asking for either. Firestore rejects such a query instead.

- If the rules allow nothing (for example a page over the cap), the query is 403.
- A `permit` that cannot be turned into a filter (a cross-document lookup, a
  datetime comparison) is left out and named in `omittedRules`; documents only it
  would allow are missing. If no permit translates, the query is 403 with the
  reasons. A `forbid` that cannot be turned into a filter makes the query 403.
- Each result is still evaluated against the `list` rule as defense in depth,
  all results of a page in one call to the rules service (up to four for 1000 small
  documents), also under imported rules ([what it costs](rules.md#performance)).
  A result that fails is dropped and logged as a translation bug. Set
  `TrustQueryFilters` to skip this check.
- A rules service without the plan endpoint gets Firestore's behaviour: a query
  that could return a document the caller may not list is rejected with 403.

### Nearest vectors

A query with `nearest` returns the documents whose stored vector is closest to the one that
you give, as Firestore's `findNearest`:

```json
{"collection": "notes", "limit": 10, "where": [{"field": "team", "op": "==", "value": "t1"}],
 "nearest": {"field": "embedding", "vector": [0.12, -0.4, 0.9], "measure": "cosine", "threshold": 0.3}}
```

- **A stored vector** is `{"__type__": "__vector__", "value": [0.1, -0.5, 0.8]}`, which is
  what the Firestore SDKs' vector type writes. Documents without one of the same length in
  the field are left out. A vector has up to 2,048 numbers.
- **`measure`** is `euclidean`, `cosine` or `dot_product`. Each document of the result has
  its `distance`. By `dot_product` the largest is the nearest. One without a distance, as the
  cosine of a vector of zeros, comes last and has `"NaN"`.
- **`threshold`** leaves out what is further away, and `limit` is up to 1,000. `orderBy`
  breaks ties. There are no cursors and no next page.
- **Filters and rules come first**: the result has the nearest of the documents that match
  and that the caller may list.
- An aggregation takes `nearest` too. A realtime listener doesn't, as in Firestore.

The result is exact. Without an index, every document that the filters match is read and
measured, so declare one for more than a few hundred documents, as in Firestore:

```json
{"collectionGroup": "notes", "queryScope": "COLLECTION", "fields": [
  {"fieldPath": "team", "order": "ASCENDING"},
  {"fieldPath": "embedding", "vectorConfig": {"dimension": 768, "flat": {}}}
]}
```

The 10 nearest of documents with 768 numbers each (`BenchmarkNearest`, Postgres 16, 4 cores):

| Documents | No index | Index on the vector | Index on the vector and the filter's field |
| --- | --- | --- | --- |
| 10,000 | 3.8 s | 31 ms | |
| 10,000, a filter leaves a tenth | 0.7 s | 45 ms | 27 ms |
| 100,000 | | 71 ms | |
| 100,000, a filter leaves a tenth | | 89 ms | 42 ms |

- **The index is flat, as Firestore's:** a query measures every vector, but in a table of
  their own that a trigger keeps up to date. So the answer is the same as without the index,
  and the time grows with the number of vectors.
- **Fields before the vector** are for equality filters. A query uses the index if it has a
  filter on each of them. Where a filter on another field leaves few of the nearest 2,000
  vectors, it goes without the index.
- **It needs [pgvector](https://github.com/pgvector/pgvector)** in Postgres. For a new
  database of the chart set `postgres.pgvector`, with an image that has it
  (`postgres.imageName`). For one that is there, run `CREATE EXTENSION vector` as a superuser.
  Without it `flyerbase indexes list` shows the index as `skipped`, and queries go on
  without one. Flyerbase looks again within the hour.
- One index serves the collections of a name and the group of all of them, whatever its
  `queryScope` is. For a vector of 768 numbers it takes
  about 4 KB, and half a millisecond when the vector is written.

For search by the meaning of a text, [search](#search) makes the vectors for you.

### Aggregations

`POST /v1/aggregate` takes a query and up to five aggregations, and computes
them in the database without reading the documents out, as Firestore's
`count()`, `sum()` and `average()`:

```json
{"collection": "cities", "where": [{"field": "state", "op": "==", "value": "CA"}], "limit": 500,
 "aggregations": [{"alias": "n", "op": "count"}, {"alias": "people", "op": "sum", "field": "pop"},
                  {"alias": "mean", "op": "avg", "field": "pop"}]}
```

The reply is `{"result": {"n": 2, "people": 4770000, "mean": 2385000}, "readAt": 99}`.

- `"consistency": "strong"` waits for every earlier write, as for queries, and `minPositions` and
  `positions` are as there.
- `count` counts the matching documents, stopping at `upTo` if given.
- `sum` adds the field's numeric values exactly and ignores other values; with
  none it is 0. `avg` is that sum as a double divided by their number, `null`
  with none; a sum too large for a double makes it infinite, as in Firestore.
  NaN and the infinities count as numbers, and a result that is one comes back
  as the string `"NaN"`, `"Infinity"` or `"-Infinity"`.
- As in Firestore, a request that sums or averages a field reads only documents
  that have the field, so a `count` beside it counts only those too.
- `limit`, if set, aggregates only the first that many documents in the query's
  order and may be over 1000; without it every matching document counts.
  Filters, `orderBy`, cursors, indexes and aliases (default `aggregate_<i>`) work
  as for queries.
- The rules narrow the query as above, and the rules see the aggregation's
  `limit` as `context.limit`. Without a limit the context has none, as
  `request.query.limit` is unset in Firestore, so a rule that caps list pages
  also refuses an unlimited count. No document comes back to check one by one, so
  an API whose rules service cannot plan refuses aggregations with 403. So is one
  where the only rule that allows it looks another document up at a path that
  depends on the document that is counted.

### Collections

`GET /v1/collections?parent={document path}` lists the ids of the
collections directly under a document, or at the top level without
`parent`, that hold at least one document, directly or further below: `{"collectionIds": [...]}`, in
byte order, read strongly. As with Firestore's `ListCollectionIds`, rules
can't grant it: only operators, workloads and callers with the `admin` role
may list collections, and anyone else gets 403.

### Missing documents

A document can be gone, or never have been there, while there are documents
below it: `items/p/lines/a` without `items/p`. Queries don't return
`items/p`, so whoever walks a database from document to document misses what is
below it. `GET /v1/missing?collection=items` lists such ids of one collection:
`{"documentIds": ["p"], "more": false}`, in byte order, read strongly. A
document that exists is never among them. `limit` is 1 to 1000 (default 1000),
and with `more` the next page begins with `after={the last id}`. Who may ask is
as for collections, which `GET /v1/collections` lists also when they hold only
missing documents.

### The commits that wrote a document

A trigger gets events one by one, and can come late or leave some out. Whoever
copies a database elsewhere and wants to keep what was written together whole
asks for the commits themselves:
`GET /v1/transactions?path=items/a&after=42` lists every commit that wrote
`items/a` after its version 42, oldest first (`after=0`: from the beginning).

```json
{"transactions": [{"transactionId": "…", "size": 2, "complete": true,
  "time": "2026-12-28T15:04:05.123456789Z", "authtype": "user", "authid": "u1",
  "writes": [
    {"path": "items/a", "version": 57, "eventId": "…", "type": "dev.flyerbase.document.v1.updated"},
    {"path": "items/b", "version": 58, "eventId": "…", "type": "dev.flyerbase.document.v1.deleted"}]}],
 "more": false}
```

- A write on its own has the id `""` and the size 1. A write that changed
  nothing has no event, so it isn't there and doesn't count.
- `complete` is false if the log no longer has all events of the commit; the
  others are listed.
- `"lost": true` is there if the log may no longer have some commits that wrote
  the document after that version ([compaction](archive.md#compaction) or an
  [erasure](erasure.md) removed them).
- `limit` is 1 to 100 (default 100), and a page ends early after 1000 writes.
  With `more`, the next page begins with `after` = the document's version in the
  last commit listed.
- It reads the log, not the projection, so it has every acknowledged write. Who
  may ask is as for collections. It shows no document's fields.

## From a terminal

`flyerbase data` prints and changes documents without a program around it:

```sh
export FLYERBASE_DATA_URL=https://data.example.com
export FLYERBASE_TOKEN=$(cat token.txt)
flyerbase data get posts/p1
flyerbase data list posts -where 'published == true' -order-by 'title desc' -limit 10
flyerbase data watch posts -where 'published == true'
flyerbase data set posts/p1 '{"title": "Hello", "likes": 2}'
flyerbase data update posts/p1 '{"likes": 3}'
flyerbase data delete posts/p1
flyerbase data load posts.jsonl
flyerbase data history posts/p1
```

`get` prints a document's fields as JSON. `list` prints a line for each document
of a collection: its path, a tab and its fields. `watch` stays and shows
[what changes](#watching-from-a-terminal). With `-json` they print the whole
document as the API gives it, with its version, times and types, one per line, for
another program to read. Control characters and the marks that turn the direction of a
text around come out as JSON escapes, such as `\u009b`, so that a document can't change
what your terminal shows. Flags can stand before or after the path. `history` says
[what happened to a document](#what-happened-to-a-document), and is the only one that
doesn't ask the API.

`set` writes a whole document, and creates it if it isn't there. `update` changes only
the fields that you name: one that holds an object is replaced as a whole, not merged.
Both print the document's new version, `posts/p1 is at version 1234`. `delete` deletes a
document. `update` and `delete` fail if it isn't there. With `-json` all three print the
API's answer. `load` writes [a whole file of documents](#many-documents-from-a-file).

- **Who asks.** The token is in the file that `-token-file` names, else in
  `$FLYERBASE_TOKEN`. Without either, the request goes out without one. The commands
  print and change what the rules let the token's owner see and change, so they also show
  whether your rules do what you meant. The token goes to the API's address and nowhere
  else, also when that address points to another one, and is never printed. No flag takes
  the token itself, since other programs on the computer could see it there.
- **Staying signed in.** A token is good for a quarter of an hour. With
  `-refresh-token-file refresh.txt` a command gets its token itself, from the
  [Auth API](auth-api.md) at `-auth-url`, else at `$FLYERBASE_AUTH_URL`, with the refresh
  token in that file. If the Auth API gives a new refresh token, the file has it before
  the command goes on: it is replaced as a whole, and only you can read it then. The refresh
  token goes to the Auth API and nowhere else, and is never printed. This doesn't go together
  with `-token-file`, and it counts more than `$FLYERBASE_TOKEN`.
- **Where.** `-url`, else `$FLYERBASE_DATA_URL`, else `http://localhost:8080`.
- **Filters.** `-where 'FIELD OP VALUE'` takes a field path and an operator as in
  [Queries](#queries), and a value in JSON, with spaces between the three:
  `-where 'title == "Jazz night"'`, `-where 'tags array-contains-any ["a", "b"]'`,
  ``-where '`zip code` == null'``. Give it several times and a document has to match all of
  them.
- **Order.** `-order-by 'FIELD'`, `'FIELD asc'` or `'FIELD desc'`, the first one first.
- **How many.** `-limit N` prints the first N documents. Without it, `list` prints them
  all. It asks for at most 100 at a time, because rules can cap a page.
- **What to write.** `set` and `update` take one JSON object: after the path, from a file
  with `-file post.json`, or from the standard input with `-file -`. In a shell it goes in
  single quotes. Numbers reach the API as you typed them.
- **Dates and other types.** JSON has no type for a point in time, for bytes or for a place, so
  what `set` and `update` write is a text or an object to begin with. A document's
  [types](adr/0016-firestore-value-types.md) are in what `get -json` prints, and `set` writes
  that back with `-document`, to the same document or another one, so that every value keeps
  its type:

  ```sh
  flyerbase data get posts/p1 -json > p1.json
  flyerbase data set posts/p1 -document p1.json
  flyerbase data get posts/p1 -json | flyerbase data set posts/p2 -document -
  ```

  You can change the file in between. Its version and times aren't written, so it goes over
  whatever is there unless you give `-if-version`. `-document -` reads the standard input.
- **The type of one value.** `set` and `update` take it from `-type`, as often as you need it:

  ```sh
  flyerbase data set posts/p1 '{"startsAt": "2026-12-31T20:00:00.000000Z"}' -type 'startsAt=timestamp'
  flyerbase data update posts/p1 '{"venue": {"place": {"latitude": 40.7, "longitude": -74}}, "price": 12}' \
    -type 'venue.place=geopoint' -type 'price=double'
  ```

  The types are `timestamp` (UTC, with six digits after the second), `bytes` (in base64),
  `reference` (a document's path), `geopoint` and `double` (a number, also if it is whole). A
  value inside another one is `venue.place`, or `dates.0` in a list. A type that doesn't exist,
  one for a value that isn't there, and a value that doesn't fit its type are errors, and
  nothing changes.
- **Not over somebody else's change.** With `-if-version 1234`, `set`, `update` and `delete`
  change the document only if it is still at version 1234 (`get -json` prints it). Else
  nothing changes, and the error says which version it is at now, or that it "is gone".
  With `-if-version 0`, `set` writes a document only if it isn't there yet.
- **What goes wrong** is on the error output, and the exit status is 1. A missing document
  "does not exist", and one that the rules keep from you, you "may not read" or "may not
  change". All come with the API's status and its own words. A query that makes no sense
  never reaches the API, and neither does content that isn't a JSON object or, for
  `-document`, isn't a document. When a rule that would let you read documents can't be
  turned into a filter (see `omittedRules` in [Queries](#queries)), `list` names it. A
  change is sent once. If the connection breaks off before the answer, the error says that
  the document may have changed all the same.

### Many documents from a file

`flyerbase data load` writes the documents of a file, one per line, as `list -json` prints
them. So you can save a collection and bring it back, or copy it to another environment:

```sh
flyerbase data list posts -json > posts.jsonl
flyerbase data load posts.jsonl -dry-run
flyerbase data load posts.jsonl
flyerbase data list posts -json | flyerbase data load - -url https://data.staging.example.com
```

It says how many documents it wrote and how many it left alone: `1197 written, 0 skipped`.

- **What a line is.** One JSON object with a document's `path`, its `data`, and `types` if
  it has any. The document is written whole, to this path, with these types, and its
  numbers stay as they are. The version, the times and whatever else is in the line don't
  count. Lines without anything in them are passed over. A line can have up to 16 MiB. With `-`
  as the file, the lines come from the standard input.
- **Many at a time.** Up to 500 documents go to the API in [one
  request](#batches-and-transactions), while the file is read, so it can be larger than your computer's
  memory. If a document is in the file twice, the later line counts, or the first one with
  `-only-new`. On a database with several shards, give `-shards N` with how many
  [shards](scaling.md) it has: each request then has documents of one shard only, as many as
  fit. Without it, `N` is 1, and the API refuses a request whose documents are on more than
  one shard. `N` is a power of two from 1 to 1024.
- **What is there already** is replaced. With `-only-new` it stays as it is and counts as
  skipped, also if somebody else makes it meanwhile. A document that was deleted isn't there.
- **To look first.** `-dry-run` writes nothing and asks nobody, so it needs neither an
  address nor a token. It names every line that isn't a document on the error output, and
  prints how many documents of each collection are in the file.
- **A file that takes long.** With `-refresh-token-file`, `load` gets each next token before
  the last one runs out. Without it, a file that takes longer than your token is good stops
  in the middle, and you can go on from there with a new one.
- **What goes wrong.** Nothing is sent twice. `load` stops, and the error says `go on with
  -from-line 501`: every document before that line is through, and with this flag the next
  `load` begins there. If a line isn't a document, that is the line. If the rules don't
  allow one of the documents in a request, none of them is written, and the line is that of
  the first. If the connection breaks off before an answer, some documents from there on
  `may be written`. Loading them again does no harm. With several shards, some later lines
  may already be written, and the error says so. If `-shards` isn't the database's number,
  the API refuses a request whose documents are on several shards, and the error names
  `-shards`.

### Watching from a terminal

`flyerbase data watch` prints what is there, and then a line for each change as it
happens, until Ctrl-C. Tabs stand between the parts of a line, here shown as spaces:

```text
$ flyerbase data watch posts -where 'open == true'
added    posts/p1  {"open":true,"title":"Jazz night"}
added    posts/p2  {"open":true,"title":"Book fair"}
changed  posts/p2  {"open":true,"title":"Book fair, day two"}
removed  posts/p1
```

- **What it follows.** A collection, with the filters, the order and the limit of `list`, or
  one document, such as `posts/p1`, which may not exist yet. `removed` means deleted, or
  that the document no longer fits the filters or the limit, or that the rules keep it from
  you now. A listener follows at most 1000 documents. Without `-limit`, `watch` says so on
  the error output when there are that many.
- **For another program.** With `-json` a line is one JSON object: `type` with `added`,
  `changed` or `removed`, `path`, and, unless it is removed, `data`, `version` and the rest
  that the API gives for a document.
- **When the connection drops**, it connects again by itself, for as long as that takes, and
  goes on from where it was ([Protocol](realtime.md#protocol)). It then prints only what is
  different from what it showed last: a document that changed twice meanwhile has one line.
- **When your token runs out.** It reads the file of `-token-file` again each time that it
  connects, so keep a newer token there. If there is none, it says that your token has run
  out, and the exit status is 1.
- **To go on for days**, give it `-refresh-token-file` and `-auth-url` instead:

  ```sh
  flyerbase data watch posts -auth-url https://auth.example.com -refresh-token-file refresh.txt
  ```

  It gets each next token before the last one runs out, and goes on from where it was. If the
  Auth API can't be reached, it asks again for as long as its token is good. If the Auth API
  says no, for example because you are blocked, that is the end, with its words.
- **What goes wrong.** If it can't connect or is refused before it has shown the first
  documents, that is an error at once. Later, only a refusal is.

### What happened to a document

`flyerbase data history` lists the changes of one document, oldest first: the version, the
time, what happened, who it was, and which fields are different since. Tabs stand between
the parts of a line, here shown as spaces:

```text
$ flyerbase data history flyers/jazz-night
41  2026-12-25T18:04:11.52Z   created  user alice                price, title
57  2026-12-26T18:30:09.107Z  changed  agent helper for alice    price
63  2026-12-27T19:12:40.9Z    deleted  user alice                price, title
$ flyerbase data history flyers/jazz-night -version 41 -json > jazz-night.json
```

It is for whoever runs the project: it asks neither this API nor the rules, but reads the
commit log itself over NATS, as [`flyerbase repair`](repair.md) does, and changes nothing there.

- **Where.** `-nats`, else `$FLYERBASE_NATS_URL`, else `nats://127.0.0.1:4222`. Where NATS wants
  a sign-in, the key is in `$FLYERBASE_NATS_NKEY`, or in the file that
  `$FLYERBASE_NATS_NKEY_FILE` names. `-project`, `-env` and `-database` say whose log it is
  (`demo`, `dev` and `default` without them), and `-shards N` how many
  [shards](scaling.md) the database has.
- **What happened.** `created`, `changed`, `deleted`, or `erased` for a document that was
  [erased for good](erasure.md). The order is the log's.
- **Which fields.** The top-level fields whose value, or its
  [type](adr/0016-firestore-value-types.md), isn't the same as before: all of them for a document that
  was made or deleted, and none for one that was erased. Names with other characters than
  ASCII letters, digits and `_` are JSON strings, such as `"zip code"`.
- **What it said then.** With `-version N`, a version from the list, it prints the whole document
  as it was after that change, as `get` does. To bring it back, save that to a file, with `-json`, and give the
  file to `flyerbase data set flyers/jazz-night -document jazz-night.json`. A version at which the
  document was deleted or erased has nothing to print, which is an error.
- **When the list begins later.** The log keeps older changes only for a while if it is
  [compacted](archive.md#compaction), and an [erasure](erasure.md) takes all that was
  before it. If the first change that is still there didn't make the document, a line on the error output says that
  the list "begins later". A document that the log has nothing of "was never there".
- **For another program.** With `-json` the list is one JSON object: `path`, `beginsLater` and
  `changes`, each with `version`, `time`, `change`, `by` (`type`, `id`, `onBehalfOf`) and
  `fields`. With `-version` too, it is the document with its `path`, `version`, `updateTime`,
  `data` and `types`.

## Search

`POST /v1/search {collection, text, limit, minVersion}` returns the documents
of a collection closest in meaning to `text`, closest first, each with its
cosine `distance` (0 is the same direction, 2 the opposite). It needs a vector
index for the collection ([semantic memory](agents.md#semantic-memory)); without
one it answers 404.

```json
{"collection": "events", "text": "jazz at the blue lantern", "limit": 5}
```

```json
{"documents": [{"path": "events/a1", "data": {"title": "Jazz night"}, "version": 42, "distance": 0.08}], "model": "embeddings"}
```

Retrieval is authorized like any read. Each candidate passes the `list` rule,
with `context.limit` and `context.search` set, and documents the caller may not
list are left out. An agent acting for a user finds only what that user may
see. `limit` is 10 by default and at most 50, and about four candidates are
ranked per result asked for. When the rules deny most of a collection, a page
can come back short.

The web SDK calls it as `collection("events").search(text, {limit})`.

The index follows the log on its own. `minVersion` waits for the projection
like a query does, but a document written moments ago may not be indexed yet.

## Times

Documents carry `createTime` and `updateTime`, the times of the events that
created and last changed them, in RFC 3339 with microseconds. Every write's
result has `updateTime`, its commit time, and realtime changes carry both.
A document's update time goes up with every write: if the clock of the replica that
takes a write is behind the last one's, the write gets the next microsecond.
`createTime` is absent when the projection started after the document was
created (a projection rebuilt from a compacted log, or rows from before these
columns existed, until their next write).

## Batches and transactions

When to use which, how to read what you just wrote, and what to do where one commit
isn't enough: [Consistency across aggregates](consistency-across-aggregates.md).

```json
{
  "reads": [{"path": "accounts/a", "version": 41}, {"path": "rates/eur", "version": 7}],
  "writes": [
    {"op": "update", "path": "accounts/a", "data": {"balance": 90}},
    {"op": "create", "path": "transfers/t1", "data": {"amount": 10}},
    {"op": "delete", "path": "holds/h1", "ifVersion": 12}
  ]
}
```

`op` is `create`, `set`, `update` (with optional `updateMask`), `merge` or
`delete`. `merge` writes the fields in `updateMask` (by default every leaf of
`data`) and creates the document if it does not exist, as Firestore's set with
merge. Mask entries are field paths (backticks quote a segment that is not an
identifier, as in queries), so `profile.name` changes one nested field and keeps
the rest of `profile`. Its value in `data` may be in its map,
`{"profile": {"name": "Ada"}}`, or under its path, `{"profile.name": "Ada"}`.
`ifVersion` is the per-write precondition, as `If-Match` is for single writes.
Version 0 means the document does not exist, which a deleted document satisfies
too, in `ifVersion` and in transaction `reads`. `ifUpdateTime` is the same with the
document's `updateTime` in place of its version. A document may appear once per
batch. The reply is
`{transactionId, writes: [{path, version, eventId, rulesetRevision}]}` in request
order.

- **Field transforms.** `create`, `set`, `update` and `merge` take
  `transforms`, applied after `data` and the mask, to the document as it is at
  commit, so concurrent writers need no transaction:

  ```json
  {"op": "update", "path": "posts/p1", "transforms": [
    {"field": "stats.views", "op": "increment", "value": 1},
    {"field": "tags", "op": "arrayUnion", "value": ["new"]},
    {"field": "editedAt", "op": "serverTimestamp"}
  ]}
  ```

  `op` is `serverTimestamp` (the event's time, the same for every write of a
  batch, as UTC RFC 3339 with six fraction digits, so timestamps order as
  strings),
  `increment`, `maximum`, `minimum` (a field that is not a number counts as
  absent), `arrayUnion` or `arrayRemove`. Elements that are not plain JSON are named in
  the transform's `types`, by their path from `value`:
  `{"field": "log", "op": "arrayUnion", "value": [{"at": "2026-01-02T03:04:05.000000Z"}], "types": {"value.0.at": "timestamp"}}`.
  Two elements are the same if their types are too. Whole numbers are added exactly, and a
  sum past the [largest or smallest](#large-whole-numbers) becomes that one, as in
  Firestore. A field takes one transform. One that
  is in the mask too is written first, or removed if `data` has no value for
  it, and then transformed. Each write's result carries `transformResults`: the new value,
  or `null` for the array transforms. The rules see the transformed document,
  and the update mask they and the event get is the set of top-level fields
  touched, as Firestore's `affectedKeys()`.
- **Value types** ([ADR-0016](adr/0016-firestore-value-types.md)). A write may
  carry `types`, naming by field path the values that are not plain JSON:
  `{"createdAt": "timestamp", "photo": "bytes", "owner": "reference", "at":
  "geopoint", "price": "double", "log.1": "timestamp"}` (array positions are
  bare numbers). Values keep canonical encodings: a timestamp is UTC RFC 3339
  with six fraction digits, bytes are standard base64, a reference is a
  document path, a geopoint is `{"latitude", "longitude"}`, and a `double`
  may be one of the strings `"NaN"`, `"Infinity"` and `"-Infinity"`, which JSON
  has no number for. A `create` or `set`
  replaces the document's map; an `update` or `merge` keeps the entries its
  mask doesn't touch and takes the write's for what it does (an entry outside
  the mask is a 400). A `serverTimestamp` types its field. An entry that names
  no value, or one of the wrong shape, is a 400. Documents carry `types` on
  reads and queries, and events in their data. Rules never see it, and filters
  and indexes only use it to tell NaN and the infinities from strings.
- **All or nothing.** Every write is authorized as it would be alone. If any is
  denied, invalid or out of date, nothing is written. The events are appended
  with JetStream atomic batch publish (NATS 2.12+), so the log holds all of them,
  with consecutive sequences, or none. A write that changes nothing isn't in
  the log: it becomes a read check (below), so the batch still commits only if
  that document stays as it was. If no write changes anything, `transactionId`
  is empty.
- **Projection.** Every event of a batch carries `transactionid` and
  `transactionsize` ([events](events.md)). The materializer never ends a database
  transaction inside a batch, so queries and reads see all of it or none.
- **Transactions.** `POST /v1/transactions/commit` also takes `reads`: the
  documents the client read and the versions it saw (0 for a document that did
  not exist). A read of a document that is also written becomes that write's
  precondition. Every other read becomes a read check: a small message at the
  head of the batch, on `fb.{project}.{env}.db.{database}.readcheck`, that
  asserts the read document's last sequence with JetStream's
  `Nats-Expected-Last-Subject-Sequence-Subject` header. The server checks all of
  them inside the atomic batch, so a transaction fails with 409 only if a
  document it read, or writes with a precondition, changed; writes to other
  documents do not disturb it, and no committer lease is needed. A document
  that it writes without either may change up to the commit, which then builds
  on the change. The client retries on 409, as Firestore clients do, and reads
  the document that moved again with the 409's `version` as `minVersion`.
  Without it the retry can read a projection that has not applied the winning
  write yet and lose again, which used up the web SDK's five attempts under
  contention. Read checks stay in the log as a record of what each transaction
  relied on; the projection, listeners and archive replay skip them. `/v1/batch`
  rejects `reads` and `queries`.

  A batch has room for 500 read checks, and a transaction may read 10,000
  documents. The rest are checked in the log just before the batch, which is then
  appended on the condition that nothing was written since, as for a query (next
  point). A commit after 2,000 reads takes about 50 ms on one machine with a single
  NATS server.
- **Queries in transactions.** Reads name documents, so they can't speak for
  what a query did *not* return: that no hold exists for an order, or that these
  three are all of them. For that, `/v1/transactions/commit` takes `queries`. Each
  is the query as it was asked, or the query of an aggregation, with `readAt` (on a
  sharded database `positions`) from its result:

  ```json
  {
    "queries": [{"collection": "holds", "where": [{"field": "orderId", "op": "==", "value": "o1"}], "limit": 50, "readAt": 812}],
    "writes": [{"op": "update", "path": "orders/o1", "data": {"state": "released"}}]
  }
  ```

  The commit is a 409 if a write since `readAt` created, changed or removed a
  document that matches the query, whoever made it. The reply names the document
  and its version: run the transaction again, and read the query with that as
  `minVersion`. Writes that don't match, in the same collection or in others, don't
  disturb it. Of a result that its `limit` cut short, give the `nextCursor` as
  `until`: what sorts after it then doesn't count either. An aggregation is refused
  for any change to what it counted or summed, even if the numbers stay the same.
  A write to a document that the rules don't let the caller list goes unnoticed, as
  the query didn't show it. Rules that look up other documents are asked as of the
  commit.

  Nothing is locked. The commit reads the log from `readAt` on for documents of the
  query's collection, and then appends its batch with the condition that the log
  still ends there (`Nats-Expected-Last-Sequence`). If any other write came first,
  it looks at that one too and tries again, up to 200 times. On a busy database
  some other write is always on its way, so after five tries it asks the other
  writers, over plain NATS, to wait for a moment: 100 ms at most, and never more than
  half of the time. Only speed depends on that, not correctness. Beside 1,400 other
  writes a second, on one machine with a single NATS server, the slowest of 50
  commits took 0.2 seconds. A commit
  looks at up to 2,000 writes to the collections queried, and is a 409 after that. A
  query of a collection group looks at every write to the database. There are at
  most 100 queries. Commit within the time that [compaction](archive.md#compaction)
  keeps full history for, a week by default, as older writes may be gone. On a sharded database, a transaction with writes can only query
  below the top-level document that it writes to, as with its reads.
- **Read-only transactions.** Reads come from the projection, which can lag the
  log, so a decision made from reads alone may rest on an old state. Commit the
  reads with no writes to check them: the server compares each read with the
  document's latest version in the log, applying the `get` rule, and returns
  409 if one has moved. `queries` are checked too, on all shards. Nothing is written. Each read is checked in turn, and
  since versions only grow, passing every check means all of them were current
  at the first one. The web SDK's `Transaction.check()` sends this.

### What was written together

Each change of a batch is an event of its own, with the transaction's id and how
many events it has. Whoever got one of them asks for the others with the
document's path and version:
`GET /v1/transactions?path=items/a&version=42` answers with the commit that wrote
version 42 of `items/a`, which also has a time and who wrote it:

```json
{"transactionId": "…", "size": 3, "complete": true, "writes": [
  {"path": "items/a", "version": 42, "eventId": "…", "type": "dev.flyerbase.document.v1.updated"},
  {"path": "items/b", "version": 43, "eventId": "…", "type": "dev.flyerbase.document.v1.created"},
  {"path": "items/c", "version": 44, "eventId": "…", "type": "dev.flyerbase.document.v1.deleted"}]}
```

- The writes are in the order of the log. One that changed nothing has no event,
  so it isn't there and doesn't count.
- A write on its own has the id `""` and the size 1.
- `complete` is false if the log no longer has some of the events. The others are
  listed.
- A version that the log doesn't have, or that another document has, is a 404.
- Who may ask is as for [collections](#collections). It answers from the log and
  shows no document's fields.

## Repeating a write safely

A client that does not know whether a write committed (a timeout, a lost
connection, a 504 with `"outcome": "unknown"`) repeats the same request
with the same idempotency key: the `Idempotency-Key` header on any write,
or `idempotencyKey` in a batch or transaction commit's body. Keys are 1 to
100 of `A-Z a-z 0-9 . _ : -`, and are scoped to the caller. Callers
without a token are all one caller, so their keys must be at least 32
characters, such as a random UUID, or another visitor's write with the
same key would be taken for a repeat. The SDKs send random keys.

- If the first attempt committed, the repeat writes nothing and returns the
  first attempt's result (versions, event ids, update times, transform
  results; `rulesetRevision` is empty), even if the document has changed
  since and the repeat's preconditions or rules would now refuse it.
- If it did not, the repeat is an ordinary write, and the first attempt can
  no longer commit: the log refuses a second message with the same id.

So a transaction runner that settles an unknown commit this way, before it
runs the transaction function again, never applies it twice. That holds for
two minutes after the first attempt (the commit log's deduplication window,
`commitlog.DedupeWindow`); settle within it. The web SDK's offline queue
sends one key per queued write.

## Write path

1. The gateway verifies the bearer token and forwards it; the Data API verifies
   it again against the Auth API's JWKS ([edge](edge.md)). A request without a
   token is unauthenticated, and the rules decide what it may do.
2. The Data API reads the document's current event and version **from the log**,
   not from the projection, so a lagging projection can never cause a stale
   read-modify-write.
3. It builds the proposed document and asks the rules engine:
   - `create` is checked against the proposed document.
   - `update` and `delete` are checked against the current document, with
     `updateMask` in the context. `PUT` over an existing document counts as an
     update, with the mask set to the fields that changed.
4. If nothing would change, it asks the log's leader whether the document is
   still at the version it read, and answers with that version. Otherwise it
   appends a `document.v1.*` event with `If-Match`-style concurrency. The event
   records the caller, the ruleset revision that allowed the write, the old and
   new data, and the mask. The commit sequence becomes the new version.

## Causality

A write made in reaction to an event names that event, so the event the
write produces joins the causal chain: same correlation id, the trigger as
its cause, one more hop, and the trigger's taint. Send the CloudEvents-style
headers a function receives in binary mode:

| Header | Meaning |
|---|---|
| `Ce-Correlationid`, `Ce-Causationid` | The trigger's correlation id and id. Both or neither. |
| `Ce-Hops` | The trigger's hops. The write gets one more. |
| `Ce-Taint` | The trigger's taint labels, carried forward. |
| `Ce-Approvalid` | A human approval the write is done under. Rules see it as `context.approval`, an entity loaded from the projection. |

Without them a write starts a new chain. An agent's event is never
shallower than the `hops` in its token, so leaving the headers off does not
reset loop protection. A write past `event.MaxHops` is refused with 422.

## Configuration

`-issuer` is the Auth API's issuer. Tokens must carry that `iss` and the
audience `fb-{project}-{env}` (override with `-audience`); keys come from
`{issuer}/.well-known/jwks.json` unless `-jwks` points elsewhere, such as the
Auth API's in-cluster address. `-trust-payload-header` instead reads claims
from an unverified `X-Jwt-Payload` header, for tests and local runs only. One
of the two is required.

`-types posts=Post,events=Event` maps each top-level collection to its Cedar
entity type. A collection with no type is closed, unless `*` names a type
for all of them (`-types '*=Doc'`, for a test ruleset open to everything). In production the rules engine
runs as a separate service (`-rules http://flyerbase-rules:8181`). Tests use it
in process.

### Pages at another address

A browser lets a page call only its own address, unless the server at the other one
agrees. If your app is at `https://app.example.com` and the Data API elsewhere, start
`flyerbase-data` with the addresses of your pages:

```sh
flyerbase-data -cors-origins=https://app.example.com,http://localhost:5173
```

[`flyerbase-realtime`](realtime.md#pages-at-another-address),
[`flyerbase-storage`](storage.md#pages-at-another-address) and the
[Auth API](auth-api.md) have the same flag, and an app needs it on each one that it calls.
The env chart's `corsOrigins` sets it on all of them that the release runs.

- A page at one of these addresses can send every request that the web SDK sends, and
  read each answer, refusals and errors too, with the headers `ETag` and `Retry-After`.
- The browser's question before a request (`OPTIONS`) is answered without a token and
  never reaches the rules or the store. All other requests need their token and pass the
  rules as before.
- An address has to match exactly, with its scheme and port, and there are no wildcards.
  Write it as browsers send it: in small letters, with no `/` at the end and without `:443`
  or `:80` where that is the usual port. The service doesn't start with anything else, and
  the error names the entry.
- Cookies are never allowed, and every answer has `Vary: Origin`, so that a cache doesn't
  give one page the answer for another.

Without the flag no page at another address can use the service.
