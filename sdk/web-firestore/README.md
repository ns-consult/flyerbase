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

## The surface

`DataStore` is what both sides provide: `doc`, `collection`, `collectionGroup`, `where`,
`orderBy`, `limit`, `startAfter`, `startAt`, `get`, `count`, `aggregate`, `create`, `set`,
`update`, `delete`, `onSnapshot`, `batch` and `runTransaction`. The
`Flyerbase` client satisfies it as is; `firestoreAdapter(firestore)` provides
it over Firestore.

- **Values read** are mapped as the [Firebase bridge](../../migrate/firebase-bridge/README.md)
  maps them: Timestamp to an RFC 3339 string with nanoseconds, GeoPoint to
  `{latitude, longitude}`, a reference to its path, Bytes to base64. Pass
  `fromFirestore` and `toFirestore` to map differently. Values written go as
  they are by default.
- **Errors** are `FlyerbaseError`s with the matching status, so `e.conflict`
  (409: already exists, aborted) and `e.status === 404` work on both sides.
- **Versions.** The web SDK has no update time, so a Firestore snapshot's
  `version` is 1 when the document exists and 0 when not. `ifVersion: 0`
  (must not exist) works; other `ifVersion` values throw. Use
  `runTransaction`, which is Firestore's own and checks its reads at commit.
- **Cursors.** `nextCursor` is the last document's path, set when a page is
  full; pass it to `startAfter`.
- **Batches with a create** commit as a transaction that checks first, since
  a web SDK batch has no create.
- **Transaction groups.** With `recordGroups: true`, a batch or transaction
  that changes two or more documents also writes a manifest,
  `_mirror_txn/{id}`, in the same commit, so the
  [Firebase bridge](../../migrate/firebase-bridge/README.md#transaction-groups)
  mirrors those documents as one Flyerbase transaction. Turn it on before a
  slice's reads flip ahead of its writes, and let clients create those
  documents in Security Rules. At most 250 mirrored documents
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
