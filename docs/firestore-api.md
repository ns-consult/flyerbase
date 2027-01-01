# Firestore-compatible endpoint

`flyerbase-firestore` serves `google.firestore.v1.Firestore` in front of the
Data API and realtime gateway, so that an app built on the Firebase SDKs
moves to Flyerbase by changing the SDK's host setting, not its code
(epic #327). It speaks:

- **gRPC**, used by the Admin SDKs, the Android and Apple SDKs, and the web
  SDK in Node.
- **REST**, the HTTP mapping of the same API, used by `firebase/firestore/lite`
  and the browser SDK's one-shot calls.
- **WebChannel**, used by the browser SDK for its Listen and Write streams.

```sh
flyerbase-firestore -flyerbase http://flyerbase-data:8080 -realtime http://flyerbase-realtime:8080 \
  -grpc :8091 -http :8092
```

`-realtime` defaults to the `-flyerbase` URL. Locally, `flyerbase-emulator`
runs the endpoint itself, in emulator mode:

```sh
flyerbase-emulator -pg "$PG" -rules ./rules -types cities=City \
  -firestore 127.0.0.1:8080 -firestore-http 127.0.0.1:8081
```

The `-firestore` address answers gRPC and HTTP together, so
`FIRESTORE_EMULATOR_HOST` can be that one address. `-firestore-http` still
serves REST and WebChannel on its own port.

In the env chart, set `firestore.enabled`, and `firestore.replicas` for more
than one replica: the chart then passes the NATS URL, a headless
`flyerbase-firestore-peers` Service and a PodDisruptionBudget.

An endpoint serves one Firestore database, `(default)` unless
`firestore.database` (the `-database` flag) names another. A request for any
other database is `not-found`, so an app that uses two never sees one's
documents in the other. Give each database its own environment.

At the edge, the `firestore` GRPCRoute and `firestore-web` HTTPRoute in
[`edge/routes.yaml`](../deploy/charts/flyerbase-env/edge/routes.yaml) send the gRPC
methods to port 8091 and the REST and WebChannel paths to port 8092, on the
env's host, so an SDK points at that host on port 443. Tokens are checked
there as on the data route ([Edge](edge.md#tokens)): a Flyerbase token, or a
Firebase ID token with the `deploy/gateway/firebase` component. A server
using the Admin SDK sends a Flyerbase workload token
([how](#a-server-with-the-admin-sdk)), since a Google OAuth
access token is not a JWT the edge can verify. Streams have no request
timeout, and the edge retries a request only when it never reached a
replica (a connect failure or refused stream), so a write is never sent twice
by it.

Open transactions live in memory unless `-nats` is set: then they are kept
in a NATS key-value bucket (`-txn-bucket`, default `FIRESTORE_TXNS`) for 270
seconds, as Firestore expires them, so a transaction may read on one replica
and commit on another.

A browser SDK stream is a WebChannel session, which runs on the replica
that opened it. With `-self` (this replica's address, such as
`$(POD_IP):8092`) and `-peers` (a DNS name that resolves to every replica)
the session id names that replica, and a request that reaches another one is
forwarded there. Only addresses that `-peers` resolves to are forwarded to. If
that replica is gone, the session went with it: the request gets `Unknown
SID`, as for any session the replica doesn't know, and the SDK opens a new
session and resumes its listens.

A browser that is closed, or loses its network, often doesn't say that it goes. Its
session ends a minute after its last request, and with it the listeners that it had.

Point the SDKs at it as you would at the Firestore emulator:
`FIRESTORE_EMULATOR_HOST=host:8091` for Admin and server SDKs,
`connectFirestoreEmulator(db, host, 8092)` on the web, and `useEmulator` on
Android. On Apple platforms, set `settings.host` to `host:8091` and
`settings.isSSLEnabled` to `false`: with `useEmulator` followed by other
settings, our test's SDK still tried TLS and never connected. Production hosts
use the SDKs' host and TLS settings instead.

On `flyerbase-emulator`, `FIRESTORE_EMULATOR_HOST` is the `-firestore`
address, which also answers HTTP. Tests with `@firebase/rules-unit-testing`
then load rules and clear documents as they do on Firebase's emulator.
Firestore refuses a query that could return a document the rules refuse;
Flyerbase may return only the allowed documents. Storage rules tests are
out of scope.

## A server with the Admin SDK

A server is a workload to Flyerbase: it has an identity where it runs, and trades that
for a Flyerbase token at the Auth API. Google's libraries do this trade by themselves,
from a credentials file of the type `external_account`, and get a new token before the
old one ends. So an unchanged Admin SDK needs that file and the host, in one place:

```js
import { initializeApp } from "firebase-admin/app";
import { getFirestore } from "firebase-admin/firestore";

initializeApp({ projectId: "shop" });
getFirestore().settings({ host: "shop-prod.example.com", ssl: true, keyFilename: "/etc/flyerbase/flyerbase.json" });
```

`keyFilename` is for this connection only, so an app that still uses other Firebase
services keeps its credentials for those. If it uses none, name the file in
`GOOGLE_APPLICATION_CREDENTIALS` instead. An app that starts with `cert(...)` has to
leave that out for Firestore. `flyerbase.json` holds no secret:

```json
{
  "type": "external_account",
  "audience": "fb-shop-prod",
  "subject_token_type": "urn:ietf:params:oauth:token-type:jwt",
  "token_url": "https://shop-prod.example.com/auth/v1/token",
  "credential_source": {"file": "/var/run/secrets/flyerbase/token"}
}
```

- **On Kubernetes**, the file it names is a projected service account token with the
  audience `flyerbase-auth`. Kubernetes keeps it fresh.
- **Elsewhere**, any OIDC issuer works. On Cloud Run or Cloud Functions, for example, take
  the identity token of Google's metadata server:
  `"credential_source": {"url": "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/identity?audience=flyerbase-auth", "headers": {"Metadata-Flavor": "Google"}}`.
  We test the file, not this one.

The Auth API has to know the issuer and the server
([Config](auth-api.md#config)):

```json
{
  "upstreams": [{"issuer": "https://accounts.google.com", "audience": "flyerbase-auth", "kind": "workload"}],
  "workloads": [{"name": "shop-server", "workload": "<sub of the token>"}]
}
```

The SDK takes a host without TLS for an emulator and then sends `Bearer owner`, which is
refused here. So inside the cluster, too, use the env's host at the gateway.

A function that the bridge kit runs needs neither the file nor the call: it takes
[one variable](../migrate/firebase-bridge/README.md#read-and-write-documents).

**What the server may do.** It is the principal `Workload::"shop-server"`. In a ruleset
from `flyerbase rules import` the policy `fs-workloads` lets workloads do everything
that a `match` statement covers, as rules don't bind Firebase's server SDKs, unless you
imported with `-no-workloads`. In your own Cedar policies, permit what it needs.
`Bearer owner`, unsigned tokens and Google's own access tokens are refused.
With `-emulator` the server is a user with the role `admin` instead, so a policy for
workloads isn't tried there.

**What it costs.** Unlike on Firebase, each access is a decision of the rules engine.
Measured with everything on one 4-core machine, 100 calls each, one at a time:

| Call | Decisions | Median | 95th percentile |
| --- | --- | --- | --- |
| `get` | 1 | 4.6 ms | 6.0 ms |
| `getAll` of 10 | 10 | 17 ms | 20 ms |
| `update` | 1 | 3.8 ms | 5.1 ms |
| Batch of 10 updates | 10 | 21 ms | 24 ms |
| Transaction, one read and one write | 2 | 9.6 ms | 11 ms |
| Query that returns 20 | 1 plan, and 1 request that checks the results | 6.4 ms | 8.4 ms |
| `count()` | 1 plan | 4.4 ms | 5.5 ms |

## Credentials

The service forwards the caller's `Authorization` and `X-Firebase-AppCheck`
headers to Flyerbase as they are (gRPC metadata, REST headers, or
WebChannel's `$httpHeaders`). The Data API and realtime gateway verify
Flyerbase tokens and Firebase ID tokens (`-firebase-project`, and
[`-firebase-tenants`](auth-api.md#people-in-a-tenant) for people in a tenant), and App Check
tokens with `-firebase-app-check`. `-emulator` adds the Firebase emulators'
convention: `Bearer owner`, which the Admin SDKs send to an emulator,
becomes an admin. Use it only locally, behind `flyerbase-emulator`. With
`flyerbase-emulator -firestore-ruleset`, `Bearer owner` is the app's server
instead, which imported rules don't block
([rules-firestore.md](rules-firestore.md#try-your-app-with-them-on-your-computer)).

## How it maps

A Firestore commit is one Data API call (`/v1/batch`, or
`/v1/transactions/commit` with a transaction's reads) that carries the
writes' update masks, field transforms and preconditions, so the Data API
applies Firestore's semantics at commit: rules see an `update` with its
mask, and server timestamps are the commit time. Two writes to the same
document in one commit, a delete with an exists precondition, and array
transforms with timestamps, bytes or references in them fall back to
reading the documents and writing them whole with `ifVersion`.

A transaction's commit also says which queries it ran, counts and sums
included, and where in the log each was read. If a write since has put a
document into a result, taken one out or changed one in it, the commit is
`ABORTED` and the SDK runs the function again. So a transaction that found no
hold on an order can't release it beside one that places a hold. Unlike
Firestore, nothing is locked: the later commit loses, and a transaction that is
open for long beside many writes to the same collection may run several times
([data-api.md](data-api.md#batches-and-transactions)).

Firestore's server SDKs lock what a transaction reads, so transactions on one
document wait for each other there. Here they run again. With the Admin SDK's
default of 5 attempts, 100 transactions started at once on one document all
committed, after 4 attempts at most, and of 200 not all did
([scaling.md](scaling.md#transactions-on-one-document)). For more than that, pass
a higher `maxAttempts` to `runTransaction`, or use `increment` without a
transaction. A read-only transaction
isn't checked, and each of its reads is of the moment it is made.

Each commit carries an idempotency key. If the Data API's answer is lost
(a broken connection, or a 504 with `"outcome": "unknown"`), the service
repeats the identical request with the same key until the answer is
definite ([data-api.md](data-api.md#repeating-a-write-safely)), so a
transaction runner that runs its function again never applies it twice. If
the outcome is still unknown after 90 seconds, inside the Data API's two
minute window, the call fails with `DEADLINE_EXCEEDED`, which the Admin
SDKs don't resend by themselves. A 504 otherwise maps to
`DEADLINE_EXCEEDED` and a 503 to `UNAVAILABLE`, as Firestore answers.

Reads see every write committed before them, so a read waits when the
projection is behind the commit log. The service repeats a read the Data API
can't serve yet (a 503, or no connection) for up to 20 seconds. After that
the call fails with `UNAVAILABLE`, or in a transaction with `ABORTED`, on
which every Firebase SDK runs the transaction again.

Between the SDK and this service, writes are at least once, as with
Firestore. When a Write stream breaks before a write is acknowledged, the
browser and mobile SDKs open a new stream and send the write again. The new
stream carries no stream token or other id that ties it to the first
attempt (the web SDK leaves the token off on purpose), so neither Firestore
nor this service can tell it is a repeat. A set, an update, an array union
or an array removal applies again with the same result. An increment counts
twice, as it does on Firestore. The same goes for a transaction whose commit was
saved but whose answer never reached the SDK: the web SDK runs its function
again. If that must not count twice, have the transaction write an id of its own
and check for it first.

Firestore's types that JSON can't carry go in the Data API's `types` map
beside the document (ADR-0016, [data-api.md](data-api.md#batches-and-transactions)),
so rules, queries and other clients see plain data. A masked write sends
only the types its mask touches, and an increment by a double types its
field. Reads, queries and realtime changes bring the map back. Timestamps are stored with six fraction digits so they
order as strings. Field paths use Firestore's syntax, backticks included.
Queries map to `/v1/query`, listeners to `/v1/listen`. OR and nested AND filters become
the Data API's `{"or": [...]}` and `{"and": [...]}` filters, and filters
and orders on `__name__` (the SDKs' document ID) compare document paths,
so Firestore's limits on disjunctions are checked there.

**Times.** `createTime`, `updateTime` and a write's result are the times of the
commits, to the microsecond, and equal what `serverTimestamp()` stored in the same
write. A document's update time goes up with every write, also when two servers'
clocks differ. `readTime` is the time of the read. An `updateTime` from a read,
a listener or a write's result works as a precondition (`lastUpdateTime` in the Admin
SDK). Some differences from Firestore:

- Where the create time isn't known, `createTime` is the update time. That is so for a
  document created before the projection's beginning, such as one rebuilt from a
  compacted log.
- The browser and mobile SDKs order what they keep by the times of their listeners and
  writes, so those get times that follow the commit log: they lie in 2020 and say nothing
  about the clock. These SDKs don't show them to an app.
- A read at an earlier time (`readTime` in a request) isn't supported.

## RPCs

`GetDocument`, `BatchGetDocuments`, `Commit`, `BeginTransaction`,
`Rollback`, `RunQuery`, `RunAggregationQuery`, `Listen` and `Write`, plus
`UpdateDocument` and `DeleteDocument` (one-write commits), `BatchWrite`
(each write on its own, as BulkWriter and `recursiveDelete` use it) and
`ListDocuments` (existing documents in name order; Flyerbase has no
"missing" documents, so `showMissing` changes nothing) and
`ListCollectionIds` (through `/v1/collections`, so only privileged callers
such as the Admin SDKs may list collections, as on Firestore).
`RunAggregationQuery` computes count, sum and average in the database
through `/v1/aggregate`; only a query with an end cursor or an offset, which
the Data API can't express, is aggregated in the service from the documents.
A sum is an integer whenever it is a whole number, since JSON doesn't say
whether the summed values were doubles.

A `Listen` query target may have cursors and a limit, not an offset; the
service keeps an end cursor itself, so documents leave the target as they move
past it. `limitToLast` comes as such a query, reversed by the SDK.
A listener has every document that its query matches, up to 10,000 (see
[Compatibility](#compatibility)).

A query that Firestore's rules would refuse, since it could find a document that
the caller may not list, finds here the documents that they may. The SDK may hold
one that the rules hide from the query and let it `get`, and then asks for it by
itself, with the label `goog-listen-tags: limbo-document`. The service refuses it
that document, so that the SDK drops it from its cache and the query ends as in a
fresh client. If the app listens to the same document by itself, or another of its
queries shows it, the query is refused instead with `permission-denied`, as on Firestore.

A `Listen` target's resume token is its realtime listener's event id. The
service sends it with `CURRENT` and after every change, and a query added
with one (an SDK reconnecting) resumes the gateway listener from it: with
nothing missed the target is current at once and no documents are resent,
and missed changes arrive as changes unless the gateway has to send a new
snapshot, which resets the target. A token the gateway can't read starts the
target over. So does every token of a single document, since the SDKs keep it when
they drop the document. A stream's read time is one point in the log for all its
current targets: the lowest of their positions, and only ever forward. The
service listens with `sync=progress`, so a target with nothing to report
still moves with the log, and a write to one document reaches the read time
after one sync from each of the other targets, not their next heartbeat.

## SDK suites

Four suites run the Firebase SDKs, unchanged
([test/firebase-sdks](../test/firebase-sdks/README.md)), in four setups:

| Suite | SDK and protocol | Emulator | Replicas | Tokens | Cluster |
| --- | --- | --- | --- | --- | --- |
| `admin` | `firebase-admin`, gRPC | yes | yes | yes | yes |
| `client` | `firebase/firestore` in Node, gRPC | yes | yes | yes | yes |
| `lite` | `firebase/firestore/lite`, REST | yes | yes | yes | yes |
| `browser` | `firebase/firestore` in Chromium, WebChannel (streaming and long polling) | yes | yes | yes | yes |
| `contention` | `firebase-admin`, 50 transactions at once on one document | no | no | yes | no |
| `server`, `tokens` | tokens that end during the run, or are missing or bad | no | no | yes | `tokens` |
| `cluster` | `firebase-admin` while replicas go away | no | no | no | yes |
| `dead` | `firebase-admin` while a dead replica still gets requests | no | yes | no | no |
| Conformance ([below](#compatibility)) | `firebase/firestore` in Node and Chromium, and lite | yes | no | no | no |
| Android and Apple | gRPC | yes | no | no | no |

- **Emulator**: `flyerbase-emulator -firestore`, on every pull request.
- **Replicas**: three replicas behind Envoy, one of them killed during the run, with the
  emulator behind them, on every pull request
  ([`replicas.sh`](../test/firebase-sdks/replicas.sh)).
- **Tokens**: the services without `-emulator`, over TLS, with tokens that the Auth API
  issues, and a commit log on three NATS servers, on every pull request ([`server.sh`](../test/firebase-sdks/server.sh)).
- **Cluster**: an env from the chart, through the gateway, with verified tokens, three
  replicas of the endpoint and a replicated log
  ([`cluster.sh`](../test/firebase-sdks/cluster.sh)). It runs when the endpoint or its
  way to it changes, and every night: once while a replica is deleted, and once with a
  projection that lags behind the log.

The [Android](../test/firebase-android/README.md) and
[Apple](../test/firebase-apple/README.md) SDKs, also unchanged, run a smoke
test over gRPC when the endpoint changes, and weekly: writes and reads,
queries, contending transactions and a listener with local writes.

## Compatibility

The Firebase JS SDK's own Firestore integration tests run weekly against
`flyerbase-firestore`
([`firestore-conformance.yml`](../.github/workflows/firestore-conformance.yml),
[test/firestore-conformance](../test/firestore-conformance/README.md)). Each
run's summary gives the pass rate and every failing test. The last numbers,
for `firebase@13.5.1` (2026-12-30):

| Suite | Protocol | Passed | Failed | Pass rate |
|---|---|---|---|---|
| `firestore/lite` | REST | 198 | 0 | 100% |
| `firestore` in Node | gRPC | 549 | 4 | 99.3% |
| `firestore` in Chromium | WebChannel | 1177 | 8 | 99.3% |

Tests the suite itself skips against an emulator (pipelines, and features
the Firestore emulator lacks) aren't counted. In Chromium each test runs twice, with the
cache in memory and in IndexedDB, and the failures are the same four as in Node. Two of
them end by a timeout and would hold up the tests after them, so the workflow leaves
them out there and its summary counts four failures.

One difference is here to stay: a string can't hold a NUL character (`\u0000`),
which Postgres can't store. Such a write or query gets `invalid-argument`. One
of the suite's tests writes random characters and fails when it draws a NUL.

These get `unimplemented`, so that an app doesn't take another answer for the one it
asked for: reads at a past time (`readTime`, also of a read-only transaction) and query
explain.

`findNearest` works, with filters, a threshold and the distance as a field. It needs no
vector index, but [it is slow on a large collection without
one](data-api.md#nearest-vectors). The one in your `firestore.indexes.json` is built if Postgres
has pgvector. A query vector with NaN in it is refused.

A document may have 1 MiB, as in Firestore and counted the same way, and a
larger one gets `invalid-argument`. The NATS server must take messages of 8 MiB
for that ([data-api.md](data-api.md#sizes)).

A request may have 18 MiB, as in
[Firestore](https://firebase.google.com/docs/firestore/quotas), over every
protocol. A larger one gets `invalid-argument` with Firestore's message, and
nothing of it is saved. Over 64 MiB, gRPC doesn't read a request any more and
answers `resource-exhausted`.

More differences stay. The four tests that fail are about the first three:

- An endpoint has one database (above), so documents can't be kept apart
  across two.
- Numeric document ids from Datastore (`__id7__`) order as the strings they
  are, not as numbers before every other id.
- `<`, `<=`, `>` and `>=` don't take a vector, an array or a map: the query
  gets `invalid-argument`. An index holds only the start of such a value, so it
  couldn't answer the range. `==`, `in` and `orderBy` work on them, and vectors
  order as in Firestore.
- A commit has at most 500 writes, a limit that Firestore used to have and took
  away. A commit above it gets `invalid-argument`. The Admin SDKs' `BulkWriter` and
  `recursiveDelete` send smaller ones by themselves.
- A transaction reads at most 10,000 documents, with their paths and versions in
  one NATS message (`max_payload`, 8 MiB in the values that come with Flyerbase),
  and 100 queries. The read that goes over the first two gets `invalid-argument`,
  which says so; more queries fail at the commit. Firestore has no such number,
  only its limits on size and time.
- A listener holds at most 10,000 documents (`-max-documents` of the realtime
  gateway, `realtime.maxDocuments` in the chart) and, when it is read, 64 MiB of
  them. Firestore has no such cap. A query that matches more never gives fewer
  documents without a word: `onSnapshot` calls its error callback with
  `invalid-argument` and the number, at the start or when a write brings the query
  past it. The web SDK's `getDocs` reads through a listener too, so it fails the
  same way. Add a `limit` or filters, or read page by page. The Admin SDKs' `get()`
  has no such cap.
- Arrays order by length and then by their values, where Firestore compares the
  values first: `[2]` comes before `[1, 2]`. Maps order by their number of
  fields first.

Everything else the suites cover works: documents, every value type,
batches, transactions, queries with filters, ordering, limits, cursors, OR and
document ID filters, collection groups, aggregations, listeners and
metadata changes, offline persistence in memory and in IndexedDB, and field transforms.

One behaviour comes from the SDK, and Google's emulator shows it too: a `null`
in the list of `in` or `array-contains-any` matches nothing on the server, but
the web SDK matches it on the client. A client that already holds a document
with `null` there, because it wrote or read it, then waits on `getDocs` without
end. Other clients get the right answer.
