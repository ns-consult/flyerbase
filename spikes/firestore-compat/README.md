# Spike: unchanged Firebase SDKs against Flyerbase

A Firestore-compatible endpoint in front of Flyerbase, to learn whether apps
written against Firestore could move without a client rewrite, and how big
that work would be. It came out of the adoption review: "Firestore-compatible
endpoint spike" was one of the proposed fixes for the cost of leaving Firebase.

## Verdict

**It works, and the full build is worth doing.** Four unchanged Firebase SDKs
read, write, query, count, run transactions and listen in real time through
this proxy, with Flyerbase storing every document and running every query:

| SDK | Transport | Result |
|---|---|---|
| `firebase-admin` 14.7 (Node) | gRPC | 7 of 7 tests pass |
| `firebase` 13.5 `firebase/firestore` in Node | gRPC (Listen and Write streams) | 4 of 4 pass |
| `firebase/firestore/lite` | REST | 1 of 1 passes |
| `firebase/firestore` in Chromium | WebChannel (streaming and forced long polling) plus REST | 8 of 8 checks pass in both modes |

Covered: create, set, merge, update with nested fields and field deletes,
delete, preconditions; Timestamp, GeoPoint, Bytes, DocumentReference and
doubles keep their types; `serverTimestamp`, `increment`, `arrayUnion`,
`arrayRemove`; equality, range, `in`, `array-contains`, `null`, `orderBy`,
`limit`, `limitToLast`, `offset`, `startAt` and `startAfter` from values or
snapshots, `endAt`, `select`; collection group queries; `count` and `sum`;
batches; transactions under contention (8 concurrent increments stay exact);
document and query listeners, including the client SDK's latency compensation
(a local snapshot with pending writes, then the server's).

Pointing an app at it is a settings change, not a rewrite. Every Firestore SDK
has a host setting (`initializeFirestore(app, {host, ssl})` on the web,
`FirebaseFirestoreSettings.Builder().setHost()` on Android, `settings.host` on
Apple platforms, `FIRESTORE_EMULATOR_HOST` or `settings({host})` for Admin).
The tests use `connectFirestoreEmulator`, which sets the same thing.

What still stands between an app and Flyerbase is not client code: it is
Security Rules (Flyerbase uses Cedar) and Firebase Auth tokens (see
[Gaps](#gaps)).

## What was built

`main.go` and friends, about 2,300 lines of Go, are one process that
implements `google.firestore.v1.Firestore` from the published protos
(`cloud.google.com/go/firestore/apiv1/firestorepb`) and calls the Flyerbase
Data API and realtime gateway over HTTP. Nothing in Flyerbase changed.

- **gRPC** (`server.go`, `query.go`, `listen.go`): `GetDocument`,
  `BatchGetDocuments`, `BeginTransaction`, `Rollback`, `Commit`, `Write`,
  `RunQuery`, `RunAggregationQuery`, `Listen`. Admin, mobile and Node client
  SDKs use this.
- **REST** (`rest.go`): the same calls in the REST mapping with proto3 JSON,
  via `protojson`. The lite SDK and the browser SDK's one-shot calls use it.
- **WebChannel** (`webchannel.go`, about 350 lines): the browser SDK's Listen
  and Write streams. Closure's wire version 8: a session per stream,
  form-encoded messages on POSTs, length-prefixed JSON arrays on a hanging GET,
  cut after each chunk when the client long-polls.
- **Writes** (`server.go` `applyOnce`): the proxy reads each written
  document, computes its next state with Firestore's semantics (update masks,
  transforms, preconditions), and commits whole documents in one Flyerbase
  batch with a version check on each. A batch that loses a race retries; a
  transaction's conflict goes back to the SDK, which retries the transaction.
- **Types** (`values.go`): JSON can't carry Firestore's types, so each stored
  document gets a sidecar field `_fstypes` naming the type of every timestamp,
  bytes, reference, geopoint and whole-valued double. Values stay queryable: a
  timestamp is a fixed width RFC 3339 string, so it sorts and filters right.
- **Times**: Flyerbase versions are log sequences, which order every write.
  Update and read times are shown as 2020-01-01 plus the version in
  microseconds, which is monotonic and maps back to the version, so
  `updateTime` preconditions work.
- **Listen**: each target is a Flyerbase realtime listener (SSE). Snapshots
  become `ADD`, the documents, `CURRENT` and a global `NO_CHANGE` with the read
  time; changes become `DocumentChange`, `DocumentDelete` or `DocumentRemove`,
  then `NO_CHANGE` once the log event's last change is in.
- **Auth**: the Firebase emulator convention. `Bearer owner` (Admin SDKs)
  becomes an admin principal; a client SDK's unsigned token from
  `mockUserToken` passes through, and Flyerbase's emulator trusts its payload.

## Gaps

Found by running SDK calls that the tests don't cover, or by design:

| Gap | Seen as | Size |
|---|---|---|
| OR filters (`Filter.or`) | `UNIMPLEMENTED`: Flyerbase ANDs filters | Medium: query compiler |
| Filters on the document ID (`FieldPath.documentId()`) | `UNIMPLEMENTED` | Small |
| `listCollections`, `listDocuments` | `UNIMPLEMENTED` | Small |
| `BulkWriter`, `recursiveDelete` (`BatchWrite` RPC) | `UNIMPLEMENTED` | Small |
| Field names outside `[A-Za-z_][A-Za-z0-9_-]*` in queries | Flyerbase rejects them | Medium: quoted paths in SQL |
| `findNearest`, pipelines, bundles, `PartitionQuery` | not attempted | Varies |
| Aggregations scan every matching document | slow on big collections | Medium: Flyerbase has no aggregation queries yet |
| Listener resume tokens are ignored | a reconnect resends the whole result | Small: the gateway already resumes |
| Read time is per target, not one consistent point across targets | multi-target snapshots can be inconsistent for a moment | Medium |
| `serverTimestamp` is the proxy's clock, update times are synthetic | `updateTime` shows 2020 dates | Small: expose commit times in the Data API |
| Reads wait for this process's last write (`minVersion`) | read-your-writes only holds with one replica | Medium: a strong read mode in the Data API |
| Transactions and WebChannel sessions live in memory | needs sticky routing or shared state with more than one replica | Medium |
| Writes are read, then written | two round trips, rules see a `set` | Medium: Firestore write semantics in the Data API |
| Security Rules | not evaluated; Cedar rules apply | Large: the rules translator |
| Firebase Auth ID tokens | only emulator tokens | Small to verify Firebase tokens; large to serve Firebase Auth itself |
| Android and Apple SDKs | not run | They speak the same gRPC as the Node client SDK |

## Estimate for the full build

About 6 to 9 weeks for one engineer, in four parts:

1. **Firestore semantics in the Data API** (2 to 3 weeks): typed values (or
   the sidecar made official), masks, transforms and preconditions in the
   commit path, commit times, a strong read mode, document ID filters, OR
   filters, quoted field paths.
2. **A `flyerbase-firestore` service** (2 to 3 weeks): this proxy hardened.
   Verify Firebase and Flyerbase tokens, keep transactions and WebChannel
   sessions in NATS KV or route them sticky through Envoy Gateway, resume
   tokens, one consistent read time across a stream's targets, the missing
   RPCs, chart and gateway routes (gRPC and HTTP).
3. **Conformance** (1 to 2 weeks): run the Firebase JS SDK's own Firestore
   integration tests, which can target an emulator host, against it in CI,
   and smoke tests from Android and iOS.
4. **Rules** (separate): the Security Rules to Cedar translator, already on the
   adoption list, is what makes this a drop-in move rather than a client-free one.

## Run it

You need Go, Node 22, a Postgres and Chromium (for the browser test).

```sh
# 1. Flyerbase's emulator with the spike's ruleset (any signed-in user may do anything)
go run ./cmd/flyerbase-emulator -addr 127.0.0.1:8090 -pg "$FLYERBASE_TEST_PG" \
  -rules spikes/firestore-compat/ruleset \
  -types notes=Doc,cities=Doc,rooms=Doc,messages=Doc,counters=Doc

# 2. The proxy: gRPC on 8091, REST and WebChannel on 8092
(cd spikes/firestore-compat && go run . -flyerbase http://127.0.0.1:8090)

# 3. The SDK tests
cd spikes/firestore-compat/sdk-tests && npm install && npm test
```
