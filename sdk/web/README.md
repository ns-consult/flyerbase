# @flyerbase/web

The browser client for a Flyerbase database: documents, queries, batches,
transactions and realtime listeners, plus [Remote Config](#remote-config)
flags. It talks to the [Data API](../../docs/data-api.md), the
[realtime gateway](../../docs/realtime.md) and the
[Config API](../../docs/config.md) over HTTP, with no runtime dependencies. It can
also [keep somebody signed in](#stay-signed-in) with the
[Auth API](../../docs/auth-api.md).

```ts
import { Flyerbase } from "@flyerbase/web";

const db = new Flyerbase({
  url: "https://api.example.com",
  token: () => auth.currentToken(), // called before each request
});

const ref = db.collection("posts").doc();
const { version } = await ref.create({ owner: "alice", title: "Hello" });
const snap = await ref.get({ minVersion: version }); // read your own write

const page = await db
  .collection("posts")
  .where("owner", "==", "alice")
  .orderBy("title")
  .limit(20)
  .get();

await db.runTransaction(async (tx) => {
  const s = await tx.get(ref);
  tx.update(ref, { likes: Number(s.get("likes") ?? 0) + 1 });
});

const stop = db
  .collection("posts")
  .where("published", "==", true)
  .orderBy("title")
  .limit(10)
  .onSnapshot((s) => render(s.docs), (err) => console.error(err));
```

## What it does

| Call | Data API |
|---|---|
| `doc(p).get({minVersion, consistency})` | `GET /v1/documents/{p}`; `consistency: "strong"` sees every write committed before the read, and never comes from the cache (also for `query.get`, `aggregate`, `count` and `onSnapshot`); a missing document is a snapshot with `exists` false. |
| `create`, `set`, `update`, `delete` | `POST`, `PUT`, `PATCH ?updateMask=`, `DELETE`; `{ifVersion}` sends `If-Match`. |
| `query.get()` | `POST /v1/query`. Without a `limit` it reads every match, in pages of 1000; rules then see no `context.limit`, so one that caps the size of a list refuses it. With a `limit`, `nextCursor` and `startAfter` page through results. On a database with several shards, pass a page's `positions` to the next as `minPositions`. |
| `startAfter(doc)`, `startAt(doc)`, `endBefore(doc)`, `endAt(doc)` | The same call, from or up to a document that you have, such as the last of a listener's `docs`. The document needs every field that the query orders by. To begin at a value, use `where` with a range. |
| `limitToLast(n)` | The same call with the order turned round: the last `n` matches, shown in the query's order. It needs an `orderBy`. The newest messages of a chat are `orderBy("at").limitToLast(50)`, and the page before them adds `endBefore(docs[0])`. |
| `where(or(filter(f, op, v), and(...)))` | OR and AND filters, nested; `documentId()` filters and orders by the document path (`where(documentId(), "in", ["a", "b"])`). |
| `query.count({upTo})`, `query.aggregate({n: count(), total: sum(f), mean: average(f)})` | `POST /v1/aggregate`: computed in the database; `{data, readAt}`. |
| `fieldPath(...segments)` | A field path for names that are not identifiers: `fieldPath("address", "zip code")` is ``address.`zip code` ``. |
| `collectionGroup(id)` | A query over every collection named `id` at any depth (`collectionGroup` in `POST /v1/query`). |
| `collection(c).search(text, {limit, minVersion})` | `POST /v1/search`: the documents closest in meaning, as `{hits: [{doc, distance}], model}`; needs a [vector index](../../docs/agents.md#semantic-memory) of the collection. |
| `snap.ref`, `ref.parent`, `ref.collection("comments")`, `collection.parent` | No call: from a snapshot to its document, and from there up and down. `snap.docs.forEach((d) => batch.delete(d.ref))` works as with Firebase. |
| `batch().commit()` | `POST /v1/batch`: all writes or none. |
| `runTransaction(fn)` | Reads record their versions; `POST /v1/transactions/commit`; `fn` runs again on 409, when `fn` fails with the conflict of `tx.check()`, or when a retry's read has not caught up (5 attempts). |
| `new Transaction(db)` then `tx.check()` | A transaction that only reads: `POST /v1/transactions/commit` with no writes, 409 if a read document has moved since. Reads alone may lag the latest writes; `check` confirms them against the log. |
| `onSnapshot` | `GET /v1/listen` over server-sent events, read with `fetch` so the token goes in the `Authorization` header. |

Listeners reconnect on their own with the last event id, so a dropped
connection costs no new snapshot when nothing changed. A query listener
receives the gateway's limit window, or without a `limit` every match (up to 10,000,
unless the gateway is configured otherwise): each callback has the ordered `docs` and
the `changes` since the one before. A change has the document's place in the list,
`oldIndex` and `newIndex`, as in Firestore: apply the changes one by one. A listener that the gateway refuses (403, 400)
reports the error and stops.

Errors are `FlyerbaseError` with the HTTP `status`; `conflict` is true for 409.
`throttled` is true for 429, too many requests from this user or address, and
`retryAfter` is how many seconds to wait, if the server said.

### An app's own objects

```ts
const posts = db.collection("posts").withConverter<Post>({
  toFirestore: (post) => ({ title: post.title, at: post.createdAt }),
  fromFirestore: (snap) => new Post(snap.id, snap.data().title, snap.data().at.toDate()),
});
const ref = await posts.add(new Post("", "Hello", new Date()));
const newest = (await posts.orderBy("at", "desc").limit(1).get()).docs[0].data(); // a Post
```

A converter that was written for Firebase can be passed as it is, and does the same: it holds for
reads, listeners, `add`, `create` and `set`, in batches and transactions too. `update` and filters
take the fields as they are stored, and `snap.get(field)` gives them.

### The same query or another one

`refEqual()`, `queryEqual()` and `snapshotEqual()` compare what two objects mean, as Firebase's
functions of these names do. A hook can use them to keep its listener while a component
makes the same query anew at each render:

```ts
import { queryEqual, type Query } from "@flyerbase/web";

const kept = useRef<Query>(query);
if (!queryEqual(kept.current, query)) kept.current = query;
useEffect(() => kept.current.onSnapshot(setPosts), [kept.current]);
```

Two queries are equal when they have the same client, collection, converter, limit and cursor, and
the same filters and orders in the same order. Two snapshots are equal when they show the same
documents with the same data; unlike Firebase's, `snapshotEqual()` leaves out the `changes` of a
listener's snapshot and the query that it came from.

### Counters, lists, server times and merges

```ts
import { arrayUnion, deleteField, increment, serverTimestamp } from "@flyerbase/web";

await post.update({ "stats.views": increment(1), tags: arrayUnion("new"), editedAt: serverTimestamp(), draft: deleteField() });
await settings.set({ theme: { dark: true }, savedAt: serverTimestamp() }, { merge: true });
```

`serverTimestamp()`, `increment(n)`, `arrayUnion(...)` and `arrayRemove(...)` stand for a
value in any map of a `create`, `set` or `update`, in batches and transactions too, and
take effect on the document as it is at the commit, so clients that count at once all
count. `deleteField()` removes a field in an update or a merge. `set` with `merge` writes
only the fields that the data has, in its maps too, and creates the document if it isn't there.
With `mergeFields: ["title", "address.city"]` it writes only those fields of the data, each
whole; for a counter or a list among them use `update` or `merge`.
They aren't allowed in a list or a filter.

This client's listeners show such a write at once. A server time is the device's until
the server has answered, where Firestore's default is `null`. A write queued with `offlineWrites` that only
counts, changes lists or sets times goes through whatever others wrote meanwhile; any
other one is refused if the document has changed. Firebase's own `serverTimestamp()`
and `deleteField()` work too; its `increment()` and list functions are an error that names the one to take.

### Value types

`Timestamp`, `Bytes`, `GeoPoint`, a `Date` and a `DocumentReference` may be
written anywhere in a document, in arrays and maps too, and in filter values
(`where("at", ">=", Timestamp.now())`). They are sent as plain JSON with a
`types` map ([value types](../../docs/data-api.md), ADR-0016), so a write
that holds one goes to `POST /v1/batch` as a batch of one. `data()` and
`get()` return them as `Timestamp`, `Bytes`, `GeoPoint` and
`DocumentReference`; a `Date` comes back as a `Timestamp`, as in Firestore.
Timestamps keep microseconds. Firebase's own classes are taken for these, for an
app that moves over piece by piece. The cache and listeners keep the type map, so
offline reads and local writes return the same classes.

### Large whole numbers

Flyerbase keeps whole numbers of up to 64 bits exact, but JavaScript rounds them
above 2^53 (`Number.MAX_SAFE_INTEGER` is 9007199254740991) when it reads JSON.
Store a larger number that your app needs exactly as a string.

## Offline

Give the client a cache and it keeps what it reads, so reads keep working
when the network doesn't:

```ts
import { Flyerbase, indexedDBCache } from "@flyerbase/web";

const db = new Flyerbase({ url, token, cache: indexedDBCache(`flyerbase-${uid}`) });

const snap = await db.doc("posts/p1").get(); // server, or the cache when offline
snap.fromCache; // true when it came from the cache
await db.doc("posts/p1").get({ source: "cache" }); // never touches the network
```

- `indexedDBCache(name)` survives reloads; `memoryCache()` lasts as long as
  the page. Use one IndexedDB name per signed-in user, and `clear()` it on
  sign-out.
- Server reads, query results, listener callbacks and your own successful
  writes, batches and transactions fill the cache. For each document the cache keeps the state with the
  highest version, so a late response never overwrites a newer one. Where an
  answer leaves open what a document holds now, the client reads it once more in
  the background: after an `update()` or a merge without `ifVersion`, unless a
  listener has the document, and when a document leaves a listener's list and
  wasn't pushed out of a full one.
- `source`: `default` falls back to the cache only when the server can't be
  reached (`fetch` throws); an answer from the server, such as a 403, is never
  replaced by cached data. `server` never falls back; `cache` never asks.
- A query offline returns the documents it returned last time, each in its
  latest cached state. They are not matched against the query again, so a
  document that changed since may no longer fit it. Only documents with a
  write that waits to be sent are: a new one that fits is in the list, one
  that no longer fits is not.
- A listener that can't reach the server shows the same, with `fromCache`, and
  then your own writes as you make them. Once the server answers, its state
  takes over; the callback comes when that differs from what was shown, or, with
  `includeMetadataChanges`, in any case. Without a cached state, or with
  `consistency: "strong"`, the listener waits for the server. One that had the
  server's state before the connection was lost keeps it, and `fromCache` stays
  `false`.
- A failing cache (quota, private browsing) never fails a read or a write.

### Writes while offline

With `offlineWrites: true` (and a cache), document writes that can't reach
the server are kept in the cache and sent when it is back:

```ts
const db = new Flyerbase({
  url,
  token,
  cache: indexedDBCache(`flyerbase-${uid}`),
  offlineWrites: true,
  onWriteError: (write, err) => toast(`${write.path} was not saved: ${err.message}`),
});

void db.doc("posts/p1").update({ title: "Edited on a train" }); // resolves once sent
```

- Reads from the cache show a queued write at once.
- Writes are sent in the order they were made, one at a time, after any that
  are already queued. The queue is retried with backoff, on the browser's
  `online` event, and when a client starts with writes left from an earlier
  page. `flushPendingWrites()` sends now; `pendingWrites()` lists the queue.
- Each queued write carries the version it was based on as `If-Match`: the
  cached version, or the version the previous queued write to the same
  document produced. If someone else changed the document meanwhile, the
  write fails with 409 instead of overwriting their change. A refused write
  (409, or the rules saying no) is dropped, its promise rejects,
  `onWriteError` is called, and the document is read again. Later queued
  writes based on it fail with 409 too. An explicit `ifVersion` is kept as
  given; `create` relies on the document not existing.
- Each queued write sends the same `Idempotency-Key` on every attempt, so a
  write whose answer was lost is not applied again, and a 504 ("may have
  committed") is retried like a lost connection. The server remembers a
  key for two minutes; a write repeated later, after its answer was lost
  and the device stayed offline, can come back as a 409 although it landed
  (the document read afterwards shows it).
- Batches and transactions are not queued: offline they fail as before.

### Your own writes in listeners

A document listener shows this client's writes at once, before the server
confirms them, with `hasPendingWrites` true. It keeps showing a write until
the listener's server state reaches the version the write produced, so it
never flickers back to the old value; a refused write is rolled back. The
callback runs when the data changes. Pass `{ includeMetadataChanges: true }`
as the third argument to also hear when only the version or
`hasPendingWrites` changes.

The writes of a `batch()` show at once too, all in one callback. A transaction's
show when the server has them: what it writes depends on what it read there.

Query listeners do the same: the client evaluates the query itself, with the
server's filter semantics and order (`src/match.ts`, tested against the
server's own case table), so a written document enters, leaves or moves in
the window at once. When the window is full, a document that would sort
after its last server document is left out until the server says what comes
before it, so the window can briefly be one short. An update to a document
the listener has never seen can't be applied locally and waits for the
server, as do queries that begin or end at a document or a `nextCursor`.

## Remote Config

Flags from the [Config API](../../docs/config.md), evaluated for the caller
over OFREP (`POST /ofrep/v1/evaluate/flags`), like Firebase Remote Config:

```ts
const rc = db.remoteConfig({ context: { targetingKey: deviceId, plan: "pro" } });
await rc.fetchAndActivate(); // true when a value changed

rc.getBoolean("banner", false);
rc.getString("greeting", "hi");
rc.getNumber("pageSize", 20);
rc.getObject("theme", { color: "blue" });
rc.getDetails("banner"); // {value, variant, reason, errorCode?}

const stop = rc.onUpdate(({ changed }) => rerender(changed)); // polls every 60 s
```

- The server sets a signed-in caller's `targetingKey` and the `flyerbase`
  attribute (uid, authType, roles) from the token. You send only your own
  context, such as a device id for a guest's sticky rollouts.
- Getters are synchronous and never throw. A flag that is missing, failed to
  evaluate or has another type returns the default.
- Fetches send `If-None-Match`, so an unchanged set costs a 304. A failed
  fetch keeps the last values. A 429 waits out its `Retry-After`.
- `onUpdate` polls every `refreshInterval` seconds (default 60), skips fetches
  while the page is hidden, and calls back only when a value, variant or error
  changed. `setContext(ctx)` fetches again for the new context.

## Storage

Upload, link, list, and delete files in a Storage bucket directly from the
browser using the caller's token:

```ts
const bucket = db.bucket("uploads");
const fileRef = bucket.object("users/alice/photo.jpg");

const info = await fileRef.upload(file); // File, Blob, Uint8Array, or ArrayBuffer
const { url, expiresAt } = await fileRef.url(); // temporary signed download URL

const page = await bucket.list("users/alice", { pageSize: 50 });
const all = await bucket.listAll("users/alice"); // follows every page

await fileRef.delete();
```

- `upload(data, { contentType })` sends the raw bytes with `Content-Type` from
  `opts.contentType`, falling back to `File`/`Blob.type` or
  `application/octet-stream`.
- Files are never cached or queued offline, and failed storage calls are never
  retried automatically.

## Task queues

Hand work to a [task queue](../../docs/functions.md#task-queues) from the browser
or Node with `db.enqueue(queue, task)`:

```ts
const task = await db.enqueue("thumbnails", {
  id: "photo-42",
  data: { photo: "photos/42.jpg" },
  delaySeconds: 60, // or at: new Date("2027-01-01T00:00:00Z")
});
// { id: "photo-42", at: Date | undefined, duplicate: false, pending: false }
```

- Pass `delaySeconds` (whole seconds, up to 30 days) or `at` (a `Date`, up to 30
  days ahead), not both.
- Giving a task an `id` makes it safe for the app to try again if a network call
  fails or times out: the API deduplicates by `id` and sets `duplicate: true`
  (and `pending: true` while the existing task has not yet finished).
- Tasks are sent once, are never kept offline, and do not wait behind pending
  offline document writes.

## Stay signed in

A token of the [Auth API](../../docs/auth-api.md) lasts fifteen minutes. A sign-in
also gives a refresh token, and `refreshToken()` makes a token source of it that
gets the next token by itself:

```ts
import { Flyerbase, refreshToken } from "@flyerbase/web";

const KEY = "refresh-token";

function start(token: string) {
  return refreshToken({
    url: "https://auth.example.com",
    refreshToken: token,
    onRefreshToken: (t) => localStorage.setItem(KEY, t), // save each new one
    onSignedOut: signOut,
  });
}

const saved = localStorage.getItem(KEY); // set after a sign-in, and kept over a reload
let session = saved ? start(saved) : undefined;
const db = new Flyerbase({ url: "https://api.example.com", token: () => session?.() });

// The other tabs of the app get this event when one of them saves or removes it.
window.addEventListener("storage", (e) => {
  if (e.storageArea !== localStorage || (e.key !== KEY && e.key !== null)) return;
  if (!e.newValue) signOut();
  else session ??= start(e.newValue); // somebody signed in over there
});

function signOut() {
  session?.signOut();
  session = undefined;
  localStorage.removeItem(KEY); // the other tabs sign out too
  showSignIn();
}
```

A new refresh token doesn't end the one before it, so a tab that is signed in goes
on with its own when another tab saves one. An app that needs none of this can give
the session to the client as it is: `new Flyerbase({ url, token: session })`.

- The Auth API has to let pages at the app's address call it: `-cors-origins`, if
  that isn't the same as its own.
- It asks for the first token when a request needs one, and for the next one a
  minute before the last one ends, or halfway through a shorter life. Many
  requests at once ask only once.
- `await session.refresh()` gets a new token right away, for example after
  somebody's claims changed. It fails if there is none to be had.
- If the Auth API can't be reached, or is in trouble, requests go on with the last
  token while it is good. After that the client counts as offline: it reads from
  its [cache](#offline), and writes that wait stay there.
- If the Auth API refuses the refresh token, requests fail with a `FlyerbaseError`
  whose `status` is 401, and `onSignedOut` is called once. The same goes for
  requests after `session.signOut()`, without the call. For somebody who signs in
  again, make a new session.

**What it means to keep a refresh token in the browser.** Every script on the page
can read `localStorage`, so a script that an attacker gets into the page (XSS) can
take the refresh token along, and use it elsewhere until it ends or the user is
signed out on every device (`accounts:signOut`). `session.signOut()` only forgets
the tokens in this tab. To lower the risk, load no scripts that you don't trust and
set a strict Content-Security-Policy. `sessionStorage` keeps the token for one tab
only and until that is closed, though a script can read it there too. An app that
can't take the risk keeps the token in memory alone, and people sign in again after a
reload, or has its own server keep it in an `HttpOnly` cookie and give the page
the short-lived tokens: `token: () => fetchTokenFromYourServer()`.

## Development

```sh
npm ci
npm test   # unit tests; integration tests run with FLYERBASE_TEST_PG set
```

The integration tests start `flyerbase-emulator`
([`cmd/flyerbase-emulator`](../../cmd/flyerbase-emulator)): embedded NATS, the
projection, the rules engine, the Data API and the realtime gateway in one
process, with unsigned tokens accepted. With `-vectors specs.json` it also
indexes those collections and serves search, embedding with the deterministic
`hash` provider in process, so no model is needed. With `-shards 4` the database
is sharded (ADR-0013); `test/shards.test.ts` runs that way. Set `FLYERBASE_EMULATOR` to a built
binary, or the tests use `go run`. It needs a Postgres; each run gets a fresh
schema.

The emulator runs with `-check-openapi`: it checks every Data API exchange
against
[`docs/schemas/openapi/data-api.openapi.json`](../../docs/schemas/openapi/data-api.openapi.json)
and lists mismatches at `GET /_emulator/openapi-mismatches`. The last
integration test fails if there are any, so the SDK and the server are held to
the same contract.
