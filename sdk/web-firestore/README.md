# @flyerbase/web-firestore

The [`@flyerbase/web`](../web/README.md) data surface over
`firebase/firestore`. It gives an app the seam of a strangler fig migration
([guide, stage 1](../../docs/migrating-from-firebase.md#1-seam-and-edge)):
call sites code against one shape, and flags decide per slice whether reads
and writes go to Firestore or Flyerbase.

```ts
import { initializeApp } from "firebase/app";
import { getFirestore } from "firebase/firestore";
import { getBoolean, getRemoteConfig } from "firebase/remote-config";
import { Flyerbase } from "@flyerbase/web";
import { firestoreAdapter, seam } from "@flyerbase/web-firestore";

const app = initializeApp(firebaseConfig);
const data = seam({
  flyerbase: new Flyerbase({ url: "https://api.example.com", token: getToken }),
  firestore: firestoreAdapter(getFirestore(app)),
  flag: (key) => getBoolean(getRemoteConfig(app), key),
});

// data.ts: the only file that imports either SDK.
export const posts = () => data.store("posts").collection("posts");
```

The package isn't on npm yet. Build it and the web SDK from a clone of this repository, and
install both in your app beside `firebase`:

```sh
for d in web web-firestore; do (cd flyerbase/sdk/$d && npm ci && npm run build && npm pack --pack-destination "$OLDPWD"); done
npm install ./flyerbase-web-*.tgz firebase
```

## The surface

`DataStore` is what both sides provide: `doc`, `collection`, `collectionGroup`, `where`,
`orderBy`, `limit`, `limitToLast`, `startAfter`, `startAt`, `endBefore`, `endAt`, `get`,
`count`, `aggregate`, `add`, `create`, `set`, `update`, `delete`, `onSnapshot`, `batch` and
`runTransaction`. The `Flyerbase` client satisfies it as is; `firestoreAdapter(firestore)` provides
it over Firestore.

- **Values** have the same form from either store: a time is a `Timestamp`, a
  place a `GeoPoint` and bytes are `Bytes`, all from `@flyerbase/web`, and a
  reference has `path`, `id` and `get()`. Change the imports of these classes
  once, when a slice moves behind the seam, and nothing changes when its flag
  flips. Writes and filters on both sides take these values and Firebase's own,
  so code that still makes a Firebase `Timestamp` goes on working. Vectors are
  the map that Firestore stores, and `NaN` and the infinities are read as `null`,
  as the [Firebase bridge](../../migrate/firebase-bridge/README.md) copies them.
  Pass `fromFirestore` and `toFirestore` to map documents differently.
- **A reference in a document** belongs to the store that the document came from.
  To follow it through the seam, take its path:
  `data.store("users").doc(post.author.path)`.
- **`withConverter`** works on both sides and through the seams, also with a
  `FirestoreDataConverter`. It gets and gives the values of `@flyerbase/web`.
- **`refEqual()`, `queryEqual()` and `snapshotEqual()`** of `@flyerbase/web` compare references,
  queries and snapshots of both sides and of the seams. Firebase's own functions don't take them.
- **A snapshot's `ref`** is the seam's own reference, and so is what its `parent` and
  `collection()` give: a write through it goes where the slice's writes go, also while
  its reads come from the other side.
- **`serverTimestamp()`, `increment()`, `arrayUnion()`, `arrayRemove()`, `deleteField()`**
  come from `@flyerbase/web`, and so does `set(data, { merge: true })`
  or `{ mergeFields: [...] }`: they do the same on both sides. An `increment()` or a list
  function at a field that `mergeFields` names is refused, because Firebase's SDK empties the
  field first. Until the server has answered, a listener has the device's time for a server time.
- **Errors** are `FlyerbaseError`s with the matching status, so `e.conflict`
  (409: already exists, aborted) and `e.status === 404` work on both sides.
- **Versions.** The web SDK has no update time, so a Firestore snapshot's
  `version` is 1 when the document exists and 0 when not. `ifVersion: 0`
  (must not exist) works; other `ifVersion` values throw. Use
  `runTransaction`, which is Firestore's own and checks its reads at commit.
- **Queries without a limit** have every match on both sides, listeners too. The
  gateway refuses a listener with more matches than it keeps for one (10,000 unless
  `realtime.maxDocuments` says otherwise).
- **A field with several kinds of value.** Flyerbase sorts times, bytes and references
  among texts, and a range on a time also finds texts that compare the same way. Firestore
  keeps each kind apart. A field that always holds the same kind sorts the same.
- **Cursors.** `nextCursor` is the last document's path, set when a page is
  full; pass it to `startAfter`. `startAfter`, `startAt`, `endBefore` and `endAt` also take a
  document of a snapshot. Two things that Firestore allows are refused on both sides:
  `limitToLast` after a start, and `limit` before an end. Firebase's SDK can't `count` a query
  that begins or ends at a document. Values instead of a document, as in `startAt(5)`, aren't
  taken: use `where` with a range.
- **Batches with a create** commit as a transaction that checks first, since
  a web SDK batch has no create.
- **Transaction groups.** With `recordGroups: true`, a batch or transaction
  that changes two or more documents also writes a manifest,
  `_mirror_txn/{id}`, in the same commit, so the
  [Firebase bridge](../../migrate/firebase-bridge/README.md#transaction-groups)
  mirrors those documents as one Flyerbase transaction. Turn it on before a
  slice's reads flip ahead of its writes, and let clients create those
  documents in Security Rules. At most 249 mirrored documents
  (`maxGroupMembers`) fit in one group, because the bridge reads and writes
  each with a ledger entry and a Flyerbase transaction holds 500 of either. A
  larger commit is refused with status 400 before anything is written. With
  `recordGroups: { include }`, only the documents that `include` returns true
  for count; give it the same function as the bridge's triggers.

## The seam

`seam({flyerbase, firestore, flag}).store(slice)` reads from Flyerbase when
`fb.{slice}.read` is on and writes to Flyerbase when `fb.{slice}.write` is
on. With both off it is the Firestore adapter, with both on the Flyerbase
client. In between (stage 5, reads flipped) reads and listeners go to
Flyerbase and writes, batches and transactions to Firestore, and the
[bridge](../../migrate/firebase-bridge/README.md) carries writes across.
`route(slice)` says where a slice goes now. Flags are read on each `store()`
call, so a flag change applies to the next one.

A reference or a listener taken before the change stays where it was. For pages
that stay open through a switch, use `liveSeam`.

## Long-lived pages

`liveSeam` takes the same options and gives stores whose references and listeners
follow the flags:

```ts
import { liveSeam } from "@flyerbase/web-firestore";

const data = liveSeam({ flyerbase, firestore, flag, onLateWrite: (w) => report(w) });

onConfigUpdate(remoteConfig, { next: async () => { await activate(remoteConfig); data.refresh(); }, error: () => {} });
document.addEventListener("visibilitychange", () => data.refresh());
```

- **References** ask for the route each time they are used, so one that is kept in a
  variable goes to the side that owns the slice now. A batch goes to the side that owns it at
  `commit()`.
- **Listeners** move when `refresh()`, or any use of the slice, finds that its reads
  have moved. The old subscription is released once, and what it still sends is dropped.
  The first query snapshot from the new side has the `changes` since the last one from the
  old side, so nothing is `added` twice. Firestore may send a snapshot from its cache first,
  with `fromCache`. A listener that got an error starts again at the next switch.
- **A transaction** stays on the side where it began, retries included. If the slice moves
  before it commits, it fails with a `RouteChangedError` and writes nothing. So do
  batches and transactions that span slices with different owners.
- **Outstanding writes.** `outstanding(slice?)` lists the writes that have no answer
  yet, each with its `owner`: the side it was sent to, which applies it or refuses it. That
  includes offline writes and what an earlier page left in the Flyerbase client's
  queue. `settled(owner)` resolves when that side has answered them all, those in
  Firestore's own queue included. While a document has a write on its way to
  one side, a write to the other is refused with a `RouteChangedError`: the older one could
  arrive later and win.
- **A write that comes too late** is either refused by the fence below, and then fails
  with a `RouteChangedError` (nothing was written, so make it again), or applied by the old
  side, and then `onLateWrite` is called.

### What the app must enforce

The seam runs in the client, so it can't stop a tab that hasn't heard of the switch, an old build, or a
device that comes back after a week. Only the server can. Before a slice's writes move, **fence**
the side that loses them:

- *To Flyerbase:* deny client writes in Firestore's Security Rules. The Admin SDK, and so
  the reverse bridge, isn't bound by them.

  ```text
  match /posts/{id} { allow write: if false; }
  ```

- *Back to Firestore:* deny them in the Cedar rules, except for the bridge.

  ```text
  @id("posts-are-written-in-firestore")
  forbid (principal, action in [Action::"create", Action::"update", Action::"delete"], resource is Post)
  unless { principal is Workload && principal.roles.contains("firebase-bridge") };
  ```

Do it in this order: put up the fence, wait until the bridge has caught up, take down the other side's
fence, change the flags. Between the fence and the flags, writes fail with status 403. Without a fence, a late write
lands on the old side, and the bridge decides by commit time: it can win over a newer one.

The app must also:

- call `refresh()` when its flags change. The seam doesn't poll.
- handle a refused write: keep what the user typed until the write has an answer. With
  Firestore's persistent cache, a write of a page that was closed is sent by the next one, and if the
  fence refuses it, only Firestore's log says so.
- on start, wait for `settled()` of the side that a slice has left before it writes there again
  what an earlier page may still have in its queue.

## Development

Tests run the same scenarios against Flyerbase and against Firestore through
the adapter. They include the shared query table
(`internal/query/testdata/match_cases.json`, which the server and the web
SDK's client-side matching use too), run as real queries on both stores. They need Postgres, the Flyerbase emulator and the Firestore
emulator jar (Java 25):

```sh
java -jar cloud-firestore-emulator-v1.23.0.jar --host=127.0.0.1 --port=8085 &
(cd ../web && npm ci && npm run build)
npm ci
FIRESTORE_EMULATOR_HOST=127.0.0.1:8085 \
FLYERBASE_TEST_PG=postgres://postgres@localhost:5432/fb \
  npm test
```

The CI job "Firestore adapter" downloads the jar that firebase-tools 16.0.1
uses and checks its SHA-256.
