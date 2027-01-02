# Firebase bridge

The mirror rule of the [strangler fig migration](../../docs/migrating-from-firebase.md#3-mirror),
shared by the forward bridge, the backfill Job, the parity check and the
reverse bridge:
**a mirrored change is applied only if it was committed later than the value
the target holds.**

```ts
import { Flyerbase } from "@flyerbase/web";
import { Mirror } from "@flyerbase/firebase-bridge";

const mirror = new Mirror({
  db: new Flyerbase({ url, token: bridgeToken }), // the firebase-bridge workload
  ignoreOrigins: ["sa:reverse-bridge@acme-prod.iam.gserviceaccount.com"],
});

const { outcome, version } = await mirror.apply({
  path: "posts/p1",
  data: { title: "Hello" }, // null for a delete
  time: "2026-12-20T08:00:00.123456Z", // the Firestore commit time
  origin: "user:abc",
});
// outcome: applied | duplicate | conflict | echo
```

## How it decides

- Each mirrored document has a ledger entry at `_mirror/{sha256(path)[:32]}`
  with the source commit time (normalized to nanoseconds), the origin and a
  hash of the data. The document and its entry commit in one
  [transaction](../../docs/data-api.md#batches-and-transactions).
- The held time is the ledger's while the document still matches the ledger.
  A document that changed without the ledger, a write made on Flyerbase
  directly, counts as newer than anything mirrored, so it always wins. That
  holds for a direct write of the same data too: the document's version is then
  later than its entry's.
- A delete leaves its ledger entry as a tombstone, so a create delivered late
  loses to it.
- A change that is not newer is a **duplicate** when its data equals what is
  held, and a **conflict** otherwise. Conflicts are stored in
  `_mirror_conflicts` with the losing change's time, origin and hash, and the
  held time and hash.
- A change whose origin is in `ignoreOrigins` is an **echo** and is dropped.
- Reads come from a projection that may lag the log. `apply` reads the ledger,
  then the document at least as new, then checks that the ledger did not move.
  A lost race (409) runs the decision again, so concurrent and out-of-order
  deliveries converge on the newest change.

The bridge workload needs a narrow policy on the mirrored collections and on
`_mirror` and `_mirror_conflicts`; [test/rules](test/rules) has one.

## Install the kit

The kit isn't on npm yet. From a checkout of this repository, pack it and the web SDK
into two files in your functions codebase:

```sh
(cd sdk/web && npm ci) && (cd migrate/firebase-bridge && npm ci)
node migrate/firebase-bridge/scripts/pack.mjs ~/acme/functions/vendor
```

Name both in the codebase's `package.json`, next to `firebase-admin` and
`firebase-functions`, and commit them. `firebase deploy` uploads them with the code:

```json
"dependencies": {
  "@flyerbase/web": "file:vendor/flyerbase-web-0.1.0.tgz",
  "@flyerbase/firebase-bridge": "file:vendor/flyerbase-firebase-bridge-0.1.0.tgz"
}
```

Both work in ES modules, and in CommonJS, which `firebase init functions` makes, from Node.js 22.12 on.
CI installs both into an empty codebase, compiles [examples/index.ts](examples/index.ts) there, also with
settings like those of `firebase init`, and loads its triggers (`npm run pack:check`).

## Cloud Functions

`@flyerbase/firebase-bridge/functions` has the forward bridge as 2nd gen
triggers. [examples/index.ts](examples/index.ts) is the shape to deploy, with a list
of collections:

```ts
const collections = ["posts", "posts/{post}/comments" /* and hundreds more */];
export const mirror = mirrorCollections(collections, { mirror: newMirror });
```

- `mirrorCollections` makes one trigger for each, here `mirror-posts` and
  `mirror-posts_comments`. You can deploy, watch and scale each by itself. A path
  names one collection, so list subcollections too. It refuses two paths whose
  functions would have the same name.
- `mirrorDatabase({ mirror })` makes one trigger for the whole database, at any depth.
  A new collection is mirrored without a deployment. Every write of the database
  starts it, and all of them share its instances. Its pattern `{document=**}` follows
  [Eventarc's rules](https://docs.cloud.google.com/eventarc/docs/path-patterns), but we
  haven't deployed it to Firebase, so try it on a test project first.
- `exclude: ["sessions", "users/{id}/drafts"]` leaves collections out, with
  everything below them. The bridge's own collections always are.
- `mirrorDocuments(pattern, {mirror, trigger})` is one trigger with a name of your
  own. It runs on
  `onDocumentWrittenWithAuthContext` with retries on. A failed apply throws,
  so Functions delivers the event again, which the rule makes safe.
- `changeFromEvent` uses the new snapshot's `updateTime` to the nanosecond as
  the commit time, or the event time for a delete. The origin is
  `{authType}:{authId}`, so the reverse bridge's writes arrive as
  `service_account:{its email}` and go in `ignoreOrigins`.
- `toFlyerbase` turns Firestore values into the web SDK's value types, which
  it writes with the Data API's type map ([ADR-0016](../../docs/adr/0016-firestore-value-types.md)),
  so they keep their types in Flyerbase: a Timestamp stays a timestamp (to
  the microsecond, as Firestore keeps it), a GeoPoint a geopoint, a vector a
  vector, bytes bytes, and a reference a reference (a `RefPath`, which the
  mirror writes as a `DocumentReference`). NaN or Infinity become null. Content hashes tag
  each type, so a Timestamp and its string never hash alike.
- `googleWorkloadToken({authUrl, audience})` gets the function's Google ID
  token from the metadata server and exchanges it at the Auth API for a
  workload token. The Auth API needs `https://accounts.google.com` as a
  `workload` upstream with that audience, and the function's service account
  registered as a workload with the `firebase-bridge` role.

Storage triggers (`onObjectFinalized`, `onObjectDeleted`) are in
[Cloud Storage](#cloud-storage).

### What it adds to the Firebase bill

| For each source write | Function invocations | Firestore reads | Firestore writes |
|---|---|---|---|
| A document, without `groups` | 1 | 0 | 0 |
| A document alone, with `groups` | 1 | 1 | 0 |
| A transaction of N documents with a manifest, with `groups` | N | about 2 × N, up to N × N | 1, and 1 delete by the TTL policy |

- The event carries the document, so nothing is read to mirror it alone. With
  `groups`, each trigger looks for a manifest, which costs a read even if there is
  none. The first one in an instance reads the other N − 1 documents for all of them there.
  If each trigger runs in an instance of its own, a transaction of 5 costs about 25 reads
  and one of 100 about 10,000: leave large ones out with `include`, or without a manifest.
- With `mirrorDatabase`, the manifest and its deletion start the function too, and so
  does each write in a collection that `exclude` names.
- `strictGroups` reads more, as [described](#transaction-groups). A delivery that is
  repeated costs the same again.
- On Flyerbase each document costs two reads, its own and its ledger entry's, and one
  transaction that writes both.

These numbers follow from the code. They aren't measured on a Firebase project.

### How fast it is

Documents written at a steady rate for 20 seconds, each again after 5 seconds, and the time
from a document's commit until its trigger was done:

| Written a second | Alone: arrived a second | half within | 99 % within | In fives with `groups`: arrived a second | half within | 99 % within |
|---|---|---|---|---|---|---|
| 50 | 50 | 0.01 s | 0.02 s | 50 | 0.02 s | 0.03 s |
| 100 | 100 | 0.01 s | 0.01 s | 100 | 0.02 s | 0.02 s |
| 200 | 200 | 0.01 s | 0.02 s | 200 | 0.01 s | 0.03 s |
| 400 | 387 | 0.15 s | 0.71 s | 400 | 0.03 s | 0.05 s |
| 800 | 318 | falls behind | | 758 | 0.55 s | 1.17 s |

So with one NATS server this machine took about 380 documents a second, and about 760 in
transactions of five. Above that the changes wait, and arrive once the writes calm down. No
trigger failed.

- **The machine** has 4 cores, which Flyerbase, its one NATS server, Postgres and the
  triggers share.
- **One NATS server is the limit,** since each mirrored document, or each group, is a
  transaction with its ledger entries, and one server takes
  [about 400 of them a second](../../docs/scaling.md#transactions-need-three-nats-servers).
  So mirror into an environment with three. On the same machine, three took 800 a second alone
  (half within 0.03 s, 99 % within 0.16 s), and about 950 in fives.
- **A transaction's triggers share the work** if they run in the same instance: the first one
  mirrors the group, and the others wait for it and report `duplicate`. Triggers in different
  instances each do all of it, and so do those with [`origins`](#where-a-change-came-from).
  The measurement had one instance, so expect less with many.
- **Not in it** is Google's part: how long an event takes to reach the trigger, the start of
  an instance, the way to your cluster, and the reads of manifests and members with `groups`.
  Your own [lag metric](#watch-that-it-keeps-up) has all of it.
- **One instance** of a function took up to 80 changes at once, Firebase's default.
- **To measure it on yours,** run [test/scale/rate.ts](test/scale/rate.ts), whose first lines say
  how.

### Watch that it keeps up

Each mirrored change logs a line `mirrored` with `path`, `outcome` and `lagSeconds`,
the time since its commit in Firestore.

- **Lag:** make a log-based distribution metric of `jsonPayload.lagSeconds` with the
  filter `jsonPayload.message="mirrored"`, and alert on its 99th percentile. Add
  `jsonPayload.outcome="applied"`, so that a second delivery doesn't count as late.
- **Backlog:** events that wait are in a Pub/Sub subscription for each trigger, whose name
  starts with `eventarc-`. Alert on its `subscription/oldest_unacked_message_age`.
- **Losses:** Firebase delivers an event again for
  [up to 24 hours](https://firebase.google.com/docs/functions/retries), then drops it.
  After a longer outage run the [backfill](#backfill) again. It copies only what is
  newer. A delete that was dropped is found by [parity](#parity).

## Where a change came from

A mirrored write is made by the bridge, so its event names the workload
`firebase-bridge`. The ledger has the latest writer only: a handler that runs late
would find the next one there. Turn on records of each change:

```ts
const mirror = new Mirror({ db, origins: { source: "projects/acme/databases/(default)" } });
```

A function on Flyerbase then asks for the write behind its event, and one on
Firebase makes the same answer from its own:

```ts
const c = await sourceOfEvent(db, event);       // a document.v1.* event on Flyerbase
const c = sourceOfTrigger(event, source);       // a Firestore trigger's event
```

| Field | What it says |
|---|---|
| `key` | Names the original write. Both functions get the same one, so use it as the idempotency key of a side effect. |
| `actor` | Who made the write: `{ known: true, type, id }`, or `{ known: false, reason }`. |
| `executor` | Who wrote it here: the bridge, for a mirrored change. |
| `time`, `commit`, `eventId` | The original commit time, the transaction's manifest, and the trigger's event. Undefined if not known. |
| `kind` | `live`, `backfill`, `repair` (a value copied to make both sides agree), `replay` (a recorded group), or `unknown`. |

- Each mirrored transaction commits one record in `_mirror_origins`, and each
  trigger leaves one in `_mirror_events/{key}`. Neither is ever changed, so a
  delay, a later write, a delete or a second delivery gives the same answer.
- The first trigger of a [transaction group](#transaction-groups) brings the others
  along. Every member has its own `key` and the same `commit`, whichever came
  first. Their `eventId`s follow with their own triggers.
- In strict mode a member can be published before the trigger that says who wrote
  it. Until then the actor isn't known, and `reason` says so.
- The backfill copies what is there, and Firestore doesn't say who wrote it.
- Set `origins` in the triggers, the backfill, the reverse bridge and a replay
  alike (`MIRROR_SOURCE` for the entry points). A write by a mirror without it is
  `unknown`. The function's own workload needs a policy to
  read both collections, which hold user ids.

### Every transition

The mirror keeps the latest state. If a document is approved at t10 and closed at
t20, and the t20 trigger runs first, the approved state never appears on
Flyerbase. The conflict record has its hash and not its values. A function that
acts on transitions needs the feed:

```ts
new Mirror({ db, origins: { source, feed: { since: "2027-01-10T00:00:00Z" } } });
```

Each trigger then leaves the write itself in `_mirror_events/{key}`, whether it won,
lost or was skipped: `type`, `before`, `after`, their commit times, and who made
it. The document stays at the winning state.

- Give a Function the trigger `_mirror_events/{key}`, `created`, and read the
  event with `transitionOf`. A delivery can repeat, so use `key` for idempotency.
  Records come in the order that the triggers ran, not that of the writes.
- `transitions(db, { since, until, path })` reads the feed again in the order of
  the commit times.
- A backfill, a repair, a replay and a second delivery add nothing. A write of
  the reverse bridge has a record with `echo`, which `transitionOf` leaves out: the
  change happened on Flyerbase and has an event there.
- When `before` and `after` are over 256 KiB together, the record has only `after`.
  `beforeOf(db, t)` then reads the previous write's record.
- **Coverage** begins at `since`. Choose a time when the triggers already run.
  History from before it was never captured, and nothing can replay it.
- `checkFeed(db, { since, until, source })` finds writes that never arrived. Each
  record names the commit time of the value it replaced, so a gap shows. With
  `source` it also compares the last record with Firestore. A document with no
  record at all is not visible to it: parity finds those.
- Records stay until `pruneRecords(db, before)` deletes them, and it deletes those
  behind `sourceOfEvent` too. The parity Job does it with `MIRROR_KEEP_DAYS`, and
  checks the feed with `PARITY_FEED_SINCE` (`firebase_feed_missing`). Keep them
  longer than the longest time a function can be down.

To move such a function, set a boundary a little ahead and deploy both sides with
it. Each acts only if `handledBy(time, boundary)` names it. Both decide by the
write's commit time, so a delay or a retry can't make both act, or none. Afterwards,
`checkHandoff(transitions(db, range), keys)` compares the keys that the sink
recorded with the feed, and lists the missing and the duplicate ones.

## Transaction groups

Each Firestore document has its own trigger, so the documents of one
Firestore transaction would arrive and apply one at a time. While a slice's
reads are on Flyerbase and its writes still on Firestore, a reader could see
one of them without the others. Transaction groups mirror them as one
Flyerbase transaction instead
([guide, flip reads](../../docs/migrating-from-firebase.md#5-flip-reads)).

1. The writer adds a manifest to the same commit: `_mirror_txn/{id}` with
   `paths` (every document changed), `deletes`, `at` (a server timestamp) and
   `expireAt`. The [seam's Firestore adapter](../../sdk/web-firestore/README.md)
   does it with `recordGroups: true`. Server code uses `groupManifest`:

   ```ts
   import { FieldValue, Timestamp } from "firebase-admin/firestore";
   import { groupCollection, groupManifest } from "@flyerbase/firebase-bridge";

   await db.runTransaction(async (t) => {
     t.set(order, { total: 5 });
     t.update(stock, { left: FieldValue.increment(-1) });
     const m = groupManifest([{ path: order.path }, { path: stock.path }],
       FieldValue.serverTimestamp(), Timestamp.fromMillis(Date.now() + 7 * 864e5));
     if (m) t.set(db.collection(groupCollection).doc(), m);
   });
   ```

2. Pass a group source to the triggers:
   `mirrorDocuments("orders/{id}", { mirror, groups })` with
   `groups = () => firestoreGroupSource(getFirestore(), (d) => Timestamp.fromDate(d))`.
   A trigger looks up the manifest that names its document, among those with
   `at` within a minute of the change, and keeps the one whose `updateTime`
   is the change's commit time. The manifest commits with its members, so the
   two times are equal; `at` only narrows the query.
3. `groupOf` reads the other members from Firestore in one `getAll`. A member
   is taken while it still holds the transaction's value: its `updateTime`
   is the commit time, or it was deleted and is still missing. A member
   written again since is left to its own trigger. Members carry the
   trigger's origin, since one transaction has one author.
4. `Mirror.applyAll` decides each member under the rule and commits all of
   them, with their ledger entries and any conflict records, in one Flyerbase
   transaction. The first member's trigger applies the group. The others find
   the same manifest and come out as duplicates, so delivery order does not
   matter.

**At most 249 documents** (`maxGroupMembers`) fit in one group. Each member
takes two reads and two writes, the document's and its ledger entry's, the
records of [where the changes came from](#where-a-change-came-from) take a few more,
and a Flyerbase transaction holds 500 of each
([limits](../../docs/data-api.md#batches-and-transactions)). Repeated writes to
a path count once, and only documents that are mirrored count.

- `groupManifest` throws a `GroupTooLargeError` for a larger group, so call it
  before the commit. Pass `{ include }` as its last argument if the triggers
  have one. The seam's adapter refuses the commit too.
- A larger group that is already committed is never split or half written.
  Its triggers log an error, do not retry, and leave a record at
  `_mirror_conflicts/group-{manifest id}` with its paths, their number and the
  limit.
- `replayGroup(source, mirror, id)` applies a recorded group from Firestore's
  current state and removes the record. Narrow the group with `include`, or
  pass `split: true` to give up on one transaction for it. Then readers on
  Flyerbase can see part of the group for a moment, so do it before the
  slice's reads flip.

**A member written again** before its group is mirrored is left out by the
default mode. A header and a detail are created at t10 and only the detail
changes at t20: until the t20 trigger runs, a reader on Flyerbase can see the
header alone, which Firestore never held. If readers of the slice can't take
that, turn on strict mode: `mirrorDocuments(pattern, { mirror, groups, strictGroups: true })`.

- A trigger then takes every group that names its document and isn't mirrored
  yet, the groups that name their members, and so on. It publishes all of
  those documents as Firestore has them now, in one Flyerbase transaction.
  Flyerbase goes from one state Firestore held to a later one. It skips the
  ones in between.
- It costs a manifest query and a ledger read for each document of the group.
- Groups that hang together and hold more than 249 documents are recorded as
  `too_large`. A change older than six days is recorded as `unproven`, since
  the manifest of another member may have expired. Nothing of either is
  written.
- Every writer of the slice must record its groups. A member that `include`
  leaves out doesn't count.

**Look for groups that are missing.** `outstandingGroups(source, db)` lists the
groups that are committed in Firestore and not whole on Flyerbase, and those on
record. With `PARITY_GROUPS=true` the parity Job pushes them as
`firebase_groups_outstanding` and `firebase_groups_oldest_timestamp_seconds`.
Alert when the oldest is older than the bridge usually takes. With
`CUTOVER_GROUPS=true` each one counts against the
[cutover check](#cutover-check).

To recover one:

1. No `reason`: its trigger hasn't run or keeps failing. Read the trigger's
   log. `replayGroup` is for recorded groups only.
2. `too_large`: `replayGroup` with a narrower `include`, or with
   `split: true` while nobody reads the slice on Flyerbase.
3. `unproven`: run parity over the slice, then `replayGroup` with
   `split: true`.

Set it up in Firestore:

- a TTL policy on `_mirror_txn` for the field `expireAt`;
- the composite index the trigger's query uses:

  ```json
  { "collectionGroup": "_mirror_txn", "queryScope": "COLLECTION",
    "fields": [{ "fieldPath": "paths", "arrayConfig": "CONTAINS" },
               { "fieldPath": "at", "order": "ASCENDING" }] }
  ```

- Security Rules that let signed-in clients create manifests and nothing
  else, for example
  `match /_mirror_txn/{id} { allow create: if request.auth != null && request.resource.data.keys().hasOnly(['paths', 'deletes', 'at', 'expireAt']); }`;
- no mirror trigger on `_mirror_txn` itself (`mirrorDocuments` ignores it).

`include` on `mirrorDocuments` limits which other members are mirrored, for
a transaction that also writes collections that are not moving. Every member
that is mirrored needs the bridge policy on its collection. Writes that
bypass the manifest, such as those from builds without the seam, are
mirrored one document at a time as before.

## Cloud Storage

`StorageMirror` mirrors a Firebase bucket into a Flyerbase bucket through the
[Storage API](../../docs/storage.md), so each mirrored upload and delete has
its `object.v1.*` event. `mirrorObjects({mirror, bucket})` returns the two
triggers, `finalized` and `deleted`; export both (see
[examples/index.ts](examples/index.ts)).

- Objects are not merged like documents, so the bridge does not apply what an
  event describes. On any event for a name it reads the object's current
  state in Cloud Storage and makes Flyerbase match: it uploads the current
  bytes, or deletes. Redelivered and out-of-order events all converge on the
  latest state.
- The ledger entry `_mirror/{hash("objects/{bucket}/{name}")}` records the
  generation mirrored, so a redelivery is a duplicate. If another instance
  recorded a newer state while an upload ran, the bridge mirrors the current
  state once more, since its upload may have landed last.
- `rename` maps Firebase names to Flyerbase names. It is needed for names that Flyerbase
  doesn't take: with a part that is empty, `.` or `..` (`a//b.png`), or with a control
  character. Without it their events fail, and the comparison below reports
  `missing_in_flyerbase`.
- The marker of an empty folder, whose name ends with a slash, is left out.
- The bridge workload needs `writeObject` and `deleteObject` on the mirrored
  paths, as well as `_mirror`. Objects that were there before the bridge are
  registered with [`flyerbase storage import`](../../docs/storage.md#importing-a-prefix).

**Custom metadata.** Flyerbase's Storage API keeps an object's bytes, size and
content type. Name the entries of custom metadata that the app needs, and the mirror
keeps them in a record beside the object:

```ts
new StorageMirror({ db, storage, source, bucket: "uploads", metadata: { keys: ["workflow"] } });
```

- The record is at `objectRecordPath(bucket, name)` in `_mirror_objects`, and goes with
  the object. It has `metadata`, `size`, `md5Hash`, `contentType`, and `source`: the
  Firebase bucket, name, `generation` and `metageneration` it was read from. The
  bytes are those of that generation.
- Export the trigger `metadataUpdated` too. An edit of the metadata alone writes the
  record and uploads nothing, so it raises no `object.v1.finalized` event. A
  function that acts on tags listens to `_mirror_objects/{id}`.
- Only listed names are copied. The names of the others are in `omitted`, without
  their values. Names that look like credentials need `credentials: true`, and
  Firebase's download tokens are never copied.
- A new content type alone is in the record too. The object keeps the one it was
  uploaded with, and the check below reports `content_type_differs`.
- Not mirrored: cache control, content disposition, encoding and language, custom
  time, holds, retention, ACLs and encryption keys. An object stored as gzip arrives
  unpacked.

**Compare the buckets** with `storageParity({ db, storage, source, bucket, metadata })`. It
lists both sides and reports `missing_in_flyerbase`, `missing_in_firebase`,
`bytes_differ`, `content_type_differs`, `metadata_differs` and `unproven`, and counts the
objects with metadata (`omitted`) or properties (`unsupported`) that Flyerbase doesn't
have. By default it compares sizes and the hash that the mirror recorded, so an object
that was copied in bulk is `unproven`. With `bytes: true` it downloads each object from
Flyerbase and compares its hash. `storageParityMetrics` renders the report for
Prometheus.

### The way back

After a prefix's uploads have moved to Flyerbase, old readers of the Firebase
bucket miss every later change. `storageReturn` copies those back and says
whether the readers can return to it. When to run each step, and what can no longer be undone,
is in [Storage and the way back](../../docs/migrating-from-firebase.md#storage-and-the-way-back).

```ts
import { objectReferences, startStorageSwitch, storageReturn } from "@flyerbase/firebase-bridge";

const slice = { name: "attachments", db, storage, firebase: getStorage().bucket("acme.appspot.com"), bucket: "uploads", prefix: "attachments/", metadata: { keys: ["workflow"] } };
const { baseline } = await startStorageSwitch(slice); // uploads are paused; move them if baseline.equal
// ... later, with uploads to Flyerbase paused:
const report = await storageReturn({ ...slice, firebaseBucket: "acme.appspot.com", references: objectReferences(source, ["posts"]) });
```

- It compares the two buckets and needs no events, so a run that crashed is run
  again, and an object that is already right is left alone.
- **New and overwritten objects** are copied with their content type and the
  metadata in their record. The object's download tokens stay, so URLs in
  documents still open it. A new object has no token: until the way back is
  closed, write `gs://{bucket}/{name}` into documents.
- **Deleted objects** are deleted in Firebase only if the baseline was equal:
  then Flyerbase had them once. Otherwise they are `unproven` and stay.
- **Stale copies can't win.** Every write to Firebase names the generation it
  replaces (`ifGenerationMatch`). One that was overtaken looks again.
- **A later upload in Firebase** isn't overwritten. An object that changed there
  after the baseline is a `conflict`, and someone must decide.
- **No loops.** A copied object carries its MD5 in the custom metadata
  `flyerbaseReturnMd5`. `StorageMirror` records such an object (`echo`) and doesn't
  upload it. A client's upload replaces the entry, and is mirrored again.
- While Flyerbase owns the prefix, give `StorageMirror` the option
  `owns: (name) => !name.startsWith("attachments/")`, so a late event of an old
  upload can't replace a newer object.

`ready` is true only if both buckets were listed and compared in full, byte by byte, after the
copy, nothing failed or is in doubt, and every reference in the documents names an
object that Firebase has, with a token that it still has. `reasons` says what is
missing and `problems` names up to 100 objects. The report is stored at
`storageReturnPath(name)`, as not ready while a run is under way.

[deploy/storage-return-job.yaml](deploy/storage-return-job.yaml) runs both steps with
[src/storage-return-main.ts](src/storage-return-main.ts).

### Download URLs

Documents often hold Firebase download URLs
(`https://firebasestorage.googleapis.com/v0/b/{bucket}/o/{name}?alt=media&token=...`),
`https://storage.googleapis.com/{bucket}/{name}` or `gs://{bucket}/{name}`.
They work only while the Firebase bucket exists. `rewriteCollection` rewrites
them, at any depth of a document, to Storage API paths
(`/v1/buckets/{bucket}/objects/{name}`), which the client fetches with its
own token:

```ts
import { rewriteCollection } from "@flyerbase/firebase-bridge";

const report = await rewriteCollection({
  db,
  collection: "users/u1/posts",
  buckets: { "acme.appspot.com": "uploads" },
  dryRun: true,
});
```

- Nothing else in a document changes: times, bytes and references stay what they are.
- Only buckets listed in `buckets` are rewritten. `rename` maps names as in
  the mirror, and `to` builds another form of link.
- Each write carries the version read (`ifVersion`), so a document written
  meanwhile is left alone and counted under `changed`; run again for those.
- Run it in stage 8, after the reverse bridge is off. While the bridge runs,
  a rewritten document flows back to Firestore, where old clients still
  expect Firebase URLs. `rewriteURLs(data, opts)` is the pure function, for
  use in your own jobs.

## Backfill

`backfill({source, mirror, name})` copies the existing documents through the
same rule, so it can run while the forward bridge is live. Start the bridge
first. Each document's `updateTime` is its commit time, so a document the
bridge already mirrored is a duplicate, and a newer bridge write wins.

- It walks the root collections, or `collections`, in document id order,
  `pageSize` at a time. With `subcollections` (the default) it walks each
  document's subcollections too, depth first. That includes those of missing
  documents, which Firestore keeps when a parent is deleted or was never
  written. Nothing is written for the missing parent itself.
- Missing parents are found with `listDocuments`, which reads the ids of the
  whole collection. Expect Firestore to bill about one more read a document.
- The bridge's own collections (`_mirror` and `_mirror_*`) are left out when it
  walks every root.
- After each page the cursor `{done, collection, lastId, counts}` is saved at
  `_mirror_backfill/{name}`, so a restarted Job resumes after the last page it
  finished. A repeated page only produces duplicates.
- `perTransaction` documents (20) are copied in one Flyerbase transaction, fewer if they are
  large, and `concurrency` transactions (8) run at once. `ratePerSecond` limits the documents.
  If a transaction can't be committed, its documents are copied one by one, so one that is
  refused doesn't hold back the others.
- `firestoreSource(getFirestore(), FieldPath.documentId())` reads with
  firebase-admin. Tests use any object with `collections` and `page`; the
  parity check also needs `get`.

As a Kubernetes Job: build the image from the repository root with
`docker build -f migrate/firebase-bridge/Dockerfile .`. Then adapt
[deploy/backfill-job.yaml](deploy/backfill-job.yaml). Its environment
variables are listed in [src/backfill-main.ts](src/backfill-main.ts). The pod
reads Firestore and gets its Flyerbase token through GKE workload identity.
Progress is logged as one JSON line per page.

### Try the copy on your computer

Before you have a cluster, you can copy your project's documents into
[`flyerbase-emulator`](../../docs/local-stack.md) under your own rules, and compare both sides. Build the kit
(`npm ci && npm run build`, first in `sdk/web` and then in this folder), and start the emulator:

```sh
flyerbase rules import -out rules firestore.rules
flyerbase-emulator -firestore-ruleset rules -firestore 127.0.0.1:8080
```

In a second terminal, sign in to Google Cloud with an account that may read the project's Firestore, and run the
programs in this folder:

```sh
gcloud auth application-default login
export FIRESTORE_PROJECT=acme-prod FLYERBASE_URL=http://127.0.0.1:8090
export FLYERBASE_TOKEN=$(printf '{"sub":"firebase-bridge","kind":"workload"}' | base64 | tr -d '=\n' | tr '/+' '_-')
node dist/src/backfill-main.js
node dist/src/parity-main.js
```

The last line of the second says `"total":0` and `"complete":true` if all came over. Then
[point your app](../../docs/rules-firestore.md#try-your-app-with-them-on-your-computer) at `127.0.0.1:8080`.

- Nothing is written to Firebase. Firestore bills the reads: [about two](#backfill) for each document copied, and the
  comparison reads every document again. For a part, set `BACKFILL_COLLECTIONS` and `PARITY_COLLECTIONS`, such as `posts,users`.
- `FIRESTORE_EMULATOR_HOST` must not be set there, or the programs read that emulator.
- Don't run your functions beside it: each document that is copied would start them, and they may send mail.
- It is a copy of personal data, and is deleted when the emulator ends, unless you gave it `-data`. Never let
  anybody else reach the emulator: it takes unsigned tokens, such as the one above.

### How long it takes

| `perTransaction` | Documents a second, one NATS server | Three NATS servers |
|---|---|---|
| 1 | 184 | 355 |
| 5 | 622 | 627 |
| 20 | 886 | 879 |
| 50 | 782 | 900 |

At 886 a second, a million documents take about 19 minutes and ten million about 3 hours.

- **What was measured:** 6,000 documents of about 250 bytes, 8 transactions at once, into an
  empty database. The backfill, Flyerbase, Postgres and NATS shared one machine with 4 cores.
  32 at once gave 964 a second.
- **Not in it** is Firestore: its pages were made up and cost no time. Neither are subcollections,
  which cost a listing for each document.
- **To measure it on yours,** run [test/scale/backfill.ts](test/scale/backfill.ts), whose first lines say how.

## Parity

`parity({source, db, name, lagSeconds})` proves the mirror is complete. Run
it until it reports zero for several days before reads flip, and once more
before the forward bridge is turned off.

- It walks the collections that either side has, below missing documents too,
  so it finds a root or a subcollection that exists only in Flyerbase. Without
  `collections` it starts from every root on both sides, except the bridge's
  own. It reads both sides beside each other, page by page, and compares each
  document's content hash. Each Firestore document is hashed after the same
  conversion the bridge applies (`toFlyerbase`), so equal data hashes equal.
- Documents changed in Firestore within `lagSeconds` (default 60) are
  counted as skipped. Every other difference is read again on both sides
  after the lag window, and reported only if it still differs. A write or a
  delete the bridge was still applying does not show up.
- The report has counts per collection (`firestore`, `flyerbase`, `matched`,
  `skipped`, `missing_in_flyerbase`, `missing_in_firestore`,
  `content_differs`), the total, and up to `maxPaths` differing paths. It is
  stored at `_mirror_parity/{name}`.
- `parityMetrics(report)` renders `firebase_parity_*` gauges in the
  Prometheus text format. Alert on `firebase_parity_total > 0`.
- Memory doesn't grow with a collection's documents, but with the differences, and with
  the ids if subcollections are listed ([figures](#time-and-memory-for-ten-million-documents)).
- Listing subcollections takes one request a document on each side, `concurrency`
  (default 8) at once. If a collection's documents have none, leave that out with
  `subcollections: false` (`PARITY_SUBCOLLECTIONS`). Flyerbase's side uses
  [`/v1/collections`](../../docs/data-api.md#collections) and `/v1/missing`,
  which workloads may call.
- When a part of either side can't be listed, `complete` is false and
  `unlisted` says which part and why, for example with a data service that has
  no `/v1/missing` yet. A report with `total` 0 proves something only if it is
  complete. `firebase_parity_complete` is 0 then; alert on it as well.

As a CronJob: [deploy/parity-cronjob.yaml](deploy/parity-cronjob.yaml) runs
[src/parity-main.ts](src/parity-main.ts) from the backfill's image with its
service account. It prints the report as one JSON line. With
`PARITY_PUSHGATEWAY` set, it pushes the gauges to a Prometheus Pushgateway.

### Time and memory for ten million documents

| | Documents | Time | A second | Memory |
|---|---|---|---|---|
| `parity` without subcollections | 10,000,000 | 4 min 4 s | 41,000 | 144 MB |
| `cutoverCheck`, which lists subcollections | 1,000,000, beside the ten million | 5 min 52 s | 2,800 | 559 MB |

- **What was measured:** Flyerbase's side and the comparison, with documents of about 120
  bytes, pages of 300 and `concurrency` 8, on one machine with 4 cores. Twelve differences were
  put there, and all were found. The program is [test/scale/parity.ts](test/scale/parity.ts).
- **Firestore's side comes on top,** since the documents there were made up. Ten million are
  33,334 pages of 300, so each 10 ms that a page takes adds up to 6 minutes. Larger pages
  (`pageSize`, at most 1,000) help.
- **Subcollections cost the most.** At this rate ten million documents take about an hour on
  Flyerbase's side, and ten million listing requests on Firestore's, at `concurrency` at once.
  Raise it (`PARITY_CONCURRENCY`, `CUTOVER_CONCURRENCY`) for so large a collection. The ids are
  held in memory for this, about 0.4 GB for a million documents, so give Node more, such as
  `NODE_OPTIONS=--max-old-space-size=8192`, and the Job as much.
- **A run can't resume.** One that is interrupted starts again. To repeat less, give each large
  collection a run of its own with `collections` and a `name`. The [backfill](#backfill) does resume.
- **What a check in pieces proves:** a slice may switch only on a cutover check that covers all
  of it, since the check has to have seen it all after writes were paused.

### Cutover check

The parity job is made for monitoring: a document that changed a moment ago is
skipped, and a run that skipped everything still reports zero. Before a slice
switches, run `cutoverCheck({source, db, name, scope, boundary})`, which counts
whatever it could not prove against the switch.

| Status | Exit code | Meaning |
|---|---|---|
| `verified` | 0 | Every document in scope was compared and is equal |
| `different` | 2 | At least one differs |
| `incomplete` | 3 | None was found to differ, but something was not compared |

- `scope` lists the collections that switch, each with all below it. An empty
  collection counts as covered once both sides have listed it as empty.
- `boundary` is when you paused the slice's writes. A document written later, or
  inside the lag window, is `skipped` and makes the check incomplete. The check
  can't notice a write to a document that it has compared already, so keep
  writes paused until the switch.
- A listing or a page that fails, and a change or a group that is still
  [on record as unsettled](#blocked-changes), make it incomplete too. Those
  records count for every slice.
- Flyerbase is read at least as new as the start of the check, so a projection
  that lags can't hide a difference.
- The report is stored at `_mirror_parity/cutover-{name}`, and says `incomplete`
  while a check runs, so an interrupted one leaves no old verdict. It has
  `scope`, `visited`, `compared`, `skipped`, `unresolved`, `unlisted`, `reasons`
  and `lastCompleteAt`.
- `mayCutOver(report, {scope, maxAgeSeconds})` gives the reasons not to switch,
  none meaning yes. It refuses a report that isn't verified, is older than 15
  minutes or doesn't cover the scope. In a pipeline, run the entry point with
  `CUTOVER_GATE=true`.
- `cutoverMetrics(report)` renders `firebase_cutover_*` gauges without labels,
  `firebase_cutover_ready` among them.

[deploy/cutover-job.yaml](deploy/cutover-job.yaml) runs
[src/cutover-main.ts](src/cutover-main.ts) as a Job, which completes only when the
slice is verified. The periodic job's exit codes have not changed.

## Run a Firebase function as it is

`run-function-main.js` runs one function of a Firebase app on the events that
Flyerbase's dispatcher sends, or for the app's own calls
([`onCall`](#call-it-from-your-app)), without a change to its code:

```sh
npm run build
node dist/src/run-function-main.js ./app/index.js sendNotification
```

The first argument is the app's module, or the folder of its package, and the
second the name that it exports the function under. The program listens on
`$PORT` (default 8080). ES modules and CommonJS both work. The app keeps its own
`firebase-functions` and `firebase-admin`, from its own `node_modules`.

| Made with | Runs on |
|---|---|
| `onDocumentCreated` | `document.v1.created` |
| `onDocumentUpdated` | `document.v1.updated` |
| `onDocumentDeleted` | `document.v1.deleted` and `document.v1.erased` |
| `onDocumentWritten` | all four |
| the same four `...WithAuthContext` | the same, with [who made the change](#who-made-the-change) |
| `onObjectFinalized` | `object.v1.finalized` |
| `onObjectDeleted` | `object.v1.deleted` |
| `onSchedule` | `schedule.v1.fired` |
| `onTaskDispatched` | `task.v1.dispatched` |
| `onMessagePublished` | `topic.v1.published` |
| `onUserCreated`, `onUserDeleted` | `auth.v1.userCreated`, `auth.v1.userDeleted` |
| `beforeUserCreated`, `beforeUserSignedIn` | [hooks of the Auth API](#run-a-blocking-function) |
| `onCall` | calls of the Firebase client SDK |

These are the ones of `firebase-functions/v2`. Their like of the
[1st generation](#functions-of-the-1st-generation) run too. With any other export the program
stops at the start and says why, as it does when it can't load the module. So it does
with `onObjectArchived` and `onObjectMetadataUpdated`: Flyerbase has no such events.

An event gets one of these answers:

| Answer | When |
|---|---|
| 204 | The function is done, with the promise that it returned. |
| 400 | The event is of another kind, for a document that the function's path doesn't fit, or can't be read. The answer says which. The function isn't called, and the event isn't sent again. |
| 500 | The function threw or its promise failed. The error is in the log, and the dispatcher sends the event again. |

To deploy one (or [all of them at once](#deploy-a-whole-codebase)), put the app with its `node_modules` into an image on top of the
kit's ([Dockerfile](Dockerfile)). One image is enough for all of the app's
functions, since a [Function](../../docs/functions.md#the-function-resource) names
its own in `args`:

```dockerfile
FROM firebase-backfill
COPY functions /app
```

```yaml
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: send-notification
spec:
  image: ghcr.io/acme/functions@sha256:...
  args: ["dist/src/run-function-main.js", "/app", "sendNotification"]
  trigger:
    document:
      path: orders/{orderId}
      events: [created]
```

What the function gets, and what it doesn't:

- Its trigger and its options are Flyerbase's: the path, the schedule, retries and
  memory come from the `Function`, not from the code.
- Timestamps, references, bytes and points are of the classes of the app's
  `firebase-admin`. An event names the types of the new document only
  ([ADR-0016](../../docs/adr/0016-firestore-value-types.md)). The old one gets the
  same where its values have the form for it. So in a deleted document, or in a
  field that the write removed, they can be what Flyerbase stores: a timestamp is
  a string then.
- An erased document comes without its fields.
- `createTime` and `updateTime` of the snapshots are the time of the event.
- `GCLOUD_PROJECT` is `FLYERBASE_PROJECT` if it isn't set.
- What the function reads and writes with the Admin SDK goes to Firebase, also through
  `event.data.ref`, until you [set where its documents are](#read-and-write-documents).
- A [topic](../../docs/functions.md#topics)'s message that was published as `json` has its text in
  `message.data` too, in base64, as Pub/Sub has it. `orderingKey` is always empty, and
  `messageId` isn't a number.
- It can't make a [dry run](../../docs/functions.md#dry-run), since the code would
  do what it always does. Such a delivery gets a 400, and the function isn't called.

### Read and write documents

While a collection still lives in Firestore, a moved function goes on writing there. Once it lives in
Flyerbase, set one variable, and the code stays as it is:

```sh
FLYERBASE_FIRESTORE_URL=https://shop-prod.example.com # the env's host, with its Firestore endpoint
FLYERBASE_AUTH_URL=https://shop-prod.example.com/auth
```

- It holds for every Firestore client of the app: `getFirestore()`, `admin.firestore()`, and
  `event.data.ref` and the like in events. Settings and credentials in the code don't matter then,
  but for others than the address, such as `ignoreUndefinedProperties`.
- It is for all collections at once. A function that needs some from Firestore still has to wait, or
  be split.
- The function comes as its own [Workload](../../docs/firestore-api.md#a-server-with-the-admin-sdk), so
  your rules decide what it may do.
- `http://127.0.0.1:8080` is for the emulator (`flyerbase-emulator -firestore 127.0.0.1:8080`). It needs no
  `FLYERBASE_AUTH_URL`.
- The program doesn't start if it can't do this, such as with a `firebase-admin` that is bundled into
  the app's own file. Tried with `firebase-admin` 10, 12 and 14.
- For a [whole codebase](#deploy-a-whole-codebase), put both in its `.env` file.
- It is about documents only. `getAuth()`, `getFunctions()` and `getStorage()` need
  [another import](#read-and-write-files).

### Who made the change

`onDocumentCreatedWithAuthContext` and its like get `authId`, the [`authid`](../../docs/events.md) of
the event, and its `authtype` as one of Firebase's words:

| `authtype` | `authType` | `authId` |
|---|---|---|
| `user`, `anonymous` | `unknown` | the user's id |
| `operator` | `unknown` | as in the event |
| `workload`, `agent` | `service_account` | its name in Flyerbase, not a service account's address |
| `unauthenticated` | `unauthenticated` | none |
| `system` | `system` | as in the event |

Firebase's list has no word for a person, and `unknown` is for everybody that it doesn't name. What it has in
`authId` for somebody who is signed in to an app isn't documented, so look at how your
code compares it.

### Functions of the 1st generation

A function made with `firebase-functions/v1`, or with `firebase-functions` before version 6, runs
as it is too, with the data and the `context` that it knows:

| Made with | Runs as |
|---|---|
| `firestore.document().onCreate`, `onUpdate`, `onDelete`, `onWrite` | `onDocumentCreated` and so on |
| `storage.object().onFinalize`, `onDelete` | `onObjectFinalized`, `onObjectDeleted` |
| `pubsub.topic().onPublish` | `onMessagePublished` |
| `pubsub.schedule().onRun` | `onSchedule` |
| `tasks.taskQueue().onDispatch` | `onTaskDispatched` |
| `auth.user().onCreate`, `onDelete` | events `auth.v1.userCreated` and `auth.v1.userDeleted`, see [users](#functions-of-users) |
| `https.onCall`, `https.onRequest` | `onCall`, `onRequest` |

Tested with versions 3.24, 4.9, 6.6 and 7.4 of `firebase-functions`.

- An instance of the 1st generation has one event or request at a time, and its code may count on
  that. So give such a `Function` `scaling.concurrency: 1`, as
  [the codebase program](#deploy-a-whole-codebase) does.
- `functions.config()` reads the variable `CLOUD_RUNTIME_CONFIG`, which Firebase sets. Set it to
  the output of `firebase functions:config:get` on one line, from a Secret if there is one in it.
  Version 7 no longer has `functions.config()`.
- Functions for the Realtime Database, Analytics, Remote Config and Test Lab don't run.

#### Functions of users

`auth.user().onCreate` and `onDelete`, and `onUserCreated` and `onUserDeleted` of
`firebase-functions/v2/identity` (version 7), run on a `Function` with a
[trigger on users](../../docs/functions.md#users).

- `onCreate` gets a `UserRecord` with what Flyerbase knows: `uid`, `email`, `emailVerified`, `displayName`,
  `phoneNumber`, `disabled`, `customClaims` (with `roles`), `providerData` with `providerId` and `uid`, and
  `metadata`. There is no `photoURL`.
- `onDelete` gets a `UserRecord` with only the `uid`, since Flyerbase keeps nothing else of somebody who was deleted. If
  the function needs more, such as the address for a last mail, keep that in a document.
- People who sign in to Firebase's own Authentication start neither: they aren't new users here. So leave
  these functions on Firebase [until sign-in has moved](../../docs/migrating-from-firebase.md#move-functions-of-users).

### Run a blocking function

A function that decides who may sign up or sign in (`beforeUserCreated` and `beforeUserSignedIn` of
`firebase-functions/v2/identity`, `auth.user().beforeCreate` and `beforeSignIn` in the 1st generation) runs as a
[blocking hook](../../docs/auth-api.md#blocking-hooks) of the Auth API. Its `Function` has neither a trigger nor `http`, and the
Auth API's configuration names it:

```yaml
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: vet-sign-up
spec:
  image: ghcr.io/acme/functions@sha256:...
  args: ["dist/src/run-function-main.js", "/app", "vetSignUp"]
  scaling: {minScale: 1}   # a sign-in waits 2 seconds at most
```

```json
"hooks": {"beforeUserCreated": "http://vet-sign-up.shop.svc.cluster.local"}
```

- There is one hook of each kind for an environment.
- An `HttpsError` refuses the sign-in with its message. Any other error refuses it too, and is in the log.
- Of the answer `customClaims` (a list of texts called `roles` becomes the user's roles), `sessionClaims`, `displayName`,
  `emailVerified: true` and `disabled` count. `photoURL` has no counterpart, which the log says.
- `ipAddress` is the address that the [edge](../../docs/edge.md) saw. Where there is none, as on your own computer, reading it is
  an error, so a function that checks it keeps people out instead of letting everybody in. Reading `locale`
  always is.
- `additionalUserInfo.profile` and `credential.claims` have the [attributes](../../docs/auth-api.md#which-provider-somebody-came-through)
  that the Auth API's configuration chooses. A function that asks for the provider's tokens (`idToken`, `accessToken`,
  `refreshToken`) is refused, and so are `beforeEmailSent` and `beforeSmsSent`.
- As long as people sign in to Firebase, its own function decides. Here `beforeUserCreated` also runs when somebody
  first comes with their Firebase token, so add the hook when sign-in moves.
- At the first call the log can have a line of `firebase-functions` about an invalid request. That is the kit, which
  has it run `onInit`.

### Run it when a task is dispatched

A function made with `onTaskDispatched` of `firebase-functions/v2/tasks` runs as it
is, with or without options, on Flyerbase `task.v1.dispatched` events. The program
does not need `FIREBASE_CONFIG`. ES modules and CommonJS both work.

```ts
import { onTaskDispatched } from "firebase-functions/v2/tasks";

export const resizePhoto = onTaskDispatched((req) => {
  // req.data, req.queueName, req.id, req.scheduledTime, req.retryCount, req.headers
});
```

`getFunctions()` of `firebase-admin/functions` goes on sending tasks to Google Cloud Tasks, for the old function.
Code that adds them takes the kit's in its place:

```ts
import { getFunctions } from "@flyerbase/firebase-bridge/tasks";

await getFunctions().taskQueue("resizePhoto").enqueue({ photo: "photos/42.jpg" }, { id: "photo-42", scheduleDelaySeconds: 60 });
```

- The task goes to the queue of the Function that [`codebase-main.js`](#deploy-a-whole-codebase) deploys, here `resize-photo`.
  A queue that you named yourself works by its name, if that is in small letters with dashes. `locations/{region}/functions/` in front is dropped.
- It needs `FLYERBASE_DATA_URL` and `FLYERBASE_AUTH_URL`, and calls the Data API with the function's own token.
  [The rules](../../docs/rules.md#task-queues) have to let it `enqueue`. Elsewhere make a `new Functions({ url, token })`.
- Errors have Firebase's codes, such as `functions/task-already-exists`. An id is free again
  [10 minutes](../../docs/functions.md#task-ids) after its task is done, not an hour.
- `dispatchDeadlineSeconds` and `uri` do nothing: the Function has the time limit, and the queue knows its Function. `headers`,
  `delete` and the queue of an extension are an error.

An app on the web SDK adds one with `db.enqueue("resize-photo", { id: "photo-42", data: { photo: "photos/42.jpg" } })`.

On a `Function`, `trigger.task` can name a `queue`. The rate and the number of tries
are Flyerbase's, in `delivery`:

```yaml
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: resize-photo
spec:
  image: ghcr.io/acme/functions@sha256:...
  args: ["dist/src/run-function-main.js", "/app", "resizePhoto"]
  trigger:
    task: {} # the queue has the Function's name
  delivery:
    rateLimit: 5/s
    maxDeliver: 5
```

The function gets a request for each event:

| Field | What it is |
|---|---|
| `req.data` | The task's data, any JSON: an object, a list, a text, a number, a boolean, or `null`. A task without data has `null`. |
| `req.queueName` | The queue's name in Flyerbase. |
| `req.id` | The task's id, the event's `ce-id`. |
| `req.scheduledTime` | The event's time, which is when the task was added. |
| `req.retryCount` | 0 the first time, and one more each time after that. It comes from `Flyerbase-Delivery-Attempt`, and is 0 without it. |
| `req.headers` | The same things under Cloud Tasks' names: `x-cloudtasks-queuename`, `x-cloudtasks-taskname`, `x-cloudtasks-taskretrycount`, `x-cloudtasks-tasketa`. |

- `retryConfig` and `rateLimits` in the function's options do nothing here. The
  `Function` file has the rate and the tries, so concurrent deliveries are not
  queued or throttled by those options. [`codebase-main.js`](#deploy-a-whole-codebase)
  writes them into that file.
- Nobody is signed in for a task, so a function must not go by `req.auth`.
- What the app gave to `onInit` runs once, before the first task.
- The answer is 2xx once the function is done, and 500 if it throws or its promise
  fails, also with an `HttpsError`, so that the task is tried again. An event of
  another kind, a subject that is not `tasks/{queue}` with one segment, or a
  CloudEvent that can't be read, gets a 400 that says why, and the function isn't
  called.

### Run it when a file changes

Functions made with `onObjectFinalized` of `firebase-functions/v2/storage` run after an
upload. The program runs those made with `onObjectDeleted` too, but no trigger sends them a
delete yet ([issue 1344](https://github.com/ns-consult/flyerbase/issues/1344)). This one gets the
files in the folder `users` of the bucket `uploads`, also those further below:

```yaml
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: make-thumbnail
spec:
  image: ghcr.io/acme/functions@sha256:...
  args: ["dist/src/run-function-main.js", "/app", "makeThumbnail"]
  trigger:
    storage:
      bucket: uploads
      prefix: users
```

- The trigger says which files count. `event.bucket` and `event.data.bucket` are the name of
  Flyerbase's bucket. A bucket in the function's options isn't compared with it, and the
  function needs none.
- A trigger for a bucket sends uploads alone. For a function made with `onObjectDeleted`, add
  `events: [deleted]` below `prefix`. An event of the other kind would get a 400: it doesn't
  start the function and isn't sent again, but is on the
  [list of failed events](../../docs/functions.md#dead-letters).
- A file that is renamed sends a delete for the old name and an upload for the new one.
- `event.data` has `bucket`, `name`, `size` as a number, `contentType`, `md5Hash`,
  `generation` and `timeCreated`. `generation` is Flyerbase's own, a text that isn't a number.
  `timeCreated` is the time of the event if the event names no other. What Flyerbase doesn't
  know, such as `metadata`, is missing.
- The event brings no bytes: the function reads the file itself. With the Admin SDK that is the
  file in Cloud Storage. [Change one import](#read-and-write-files) to get Flyerbase's.

### Read and write files

Server code that uses `getStorage()` of the Admin SDK reaches Flyerbase's files with the kit's:

```ts
import { getStorage } from "@flyerbase/firebase-bridge/storage"; // was "firebase-admin/storage"

const bucket = getStorage().bucket(event.data.bucket);
const [image] = await bucket.file(event.data.name).download();
await bucket.file(`thumbs/${event.data.name}`).save(await smaller(image), { contentType: "image/webp" });
```

- It needs `FLYERBASE_STORAGE_URL`, the address of the [Storage API](../../docs/storage.md), and
  `FLYERBASE_AUTH_URL`. It calls with the function's own token, so your rules have to let the
  function's Workload `readObject`, `writeObject` and `deleteObject`. Outside a function of
  Flyerbase, make a `new Storage({ url, token })`.
- `FLYERBASE_BUCKETS` says which bucket a name of Firebase's is, as in
  `acme.appspot.com=uploads,acme-media=media`. `codebase-main.js` sets it from `--bucket`.
  `bucket()` without a name takes `storageBucket` of `FIREBASE_CONFIG`, or else the only one in
  `FLYERBASE_BUCKETS`.
- A file has `download`, `save`, `createReadStream`, `createWriteStream`, `exists`, `getMetadata`,
  `copy`, `move`, `rename`, `delete` and `getSignedUrl`, and a bucket `upload`, `getFiles` and
  `deleteFiles` with a `prefix`. Errors have a `code`, such as 404.
- Other options are an error, among them custom metadata, `cacheControl` and `public`: the Storage
  API doesn't keep them. So are pages of `getFiles`, which always answers all files that the
  function may read.
- An upload is one request, and its bytes are in memory until then. The Storage API's `-max-size`
  says how large it may be.
- A signed address is for reading and is good for 15 minutes. One that has to last longer is an
  error. Don't save such an address in a document: save
  the file's name.
- A file that a function writes starts the functions of its bucket too, as on Firebase.

### Call it from your app

A function made with `onCall` of `firebase-functions/v2/https` runs as it is too, and
the app goes on calling it with the Firebase client SDK:

```sh
export FLYERBASE_ISSUER=https://auth.acme-prod.example
export FLYERBASE_AUDIENCE=fb-acme-prod
node dist/src/run-function-main.js ./app/index.js placeOrder
```

```ts
const placeOrder = httpsCallableFromURL(getFunctions(), "https://place-order.acme.example");
await placeOrder({ item: "coffee" });
```

The program checks the caller's token itself, since `firebase-functions` knows
nothing of those that Flyerbase's [Auth API](../../docs/auth-api.md) gives:

| Variable | What it is |
|---|---|
| `FLYERBASE_ISSUER` | Who gives the tokens. Without it the program stops at the start. |
| `FLYERBASE_AUDIENCE` | For whom they are. Without it the program stops at the start. |
| `FLYERBASE_JWKS_URL` | The issuer's keys. Default: `/.well-known/jwks.json` under the issuer. |
| `FLYERBASE_FIREBASE_PROJECT` | The id of a Firebase project whose callers come in too, with the ID tokens of Firebase Authentication. Without it only Flyerbase's do. |
| `FLYERBASE_FIREBASE_APP_CHECK` | The number (not the id) of the Firebase project whose App Check tokens count. Without it none does. |

| Call | What happens |
|---|---|
| Without a token | The function runs without `request.auth`. |
| With a good token | `request.auth.uid` is the caller, and `request.auth.token` has all claims. |
| With any other | 401 with `UNAUTHENTICATED`, and the function isn't called. |
| When the keys can't be had | 503 with `UNAVAILABLE`, and the function isn't called. |

- An `HttpsError` arrives with its status, message and details. Any other error
  arrives as `INTERNAL` and is in the log.
- Preflight requests and refusals follow the function's `cors`.
- A call can have up to 10 MB, as in Firebase.
- Anything in the log that looks like a token is written as `[token]`.
- An app that keeps Firebase Authentication needs `FLYERBASE_FIREBASE_PROJECT`, and the
  edge [has to accept its tokens](../../docs/edge.md#tokens) too. The checks are
  [those of the services](../../docs/auth-api.md#calling-services-with-firebase-id-tokens), with
  two differences. `request.auth.uid` is always the uid that Firebase has, and the program doesn't look up
  whether somebody is disabled. People in an Identity Platform tenant are refused.
- With `FLYERBASE_FIREBASE_APP_CHECK` the program checks App Check tokens, and `request.app`
  is the app of a good one. Without a good one a function with `enforceAppCheck`
  refuses the call, and any other is called without `request.app`, as on Cloud Functions.
  Without the variable nobody checks them: `request.app` stays empty, and a function
  with `enforceAppCheck` refuses every call.
- For a caller who signed in with Flyerbase, `request.auth.token` has custom claims at the top and
  `firebase.sign_in_provider`, [as Firebase has them](../../docs/auth-api.md#facts-about-the-user). So
  `request.auth.rawToken` isn't the caller's token. That is in `request.rawRequest.headers.authorization`.
- `consumeAppCheckToken` doesn't work: `request.app.alreadyConsumed` is always `false`, so a
  function that counts on it isn't safe from a token that is sent twice.
- `firebase-functions` runs with `FIREBASE_DEBUG_MODE`, as in the Firebase emulator, so
  that it reads the tokens that the program has checked and doesn't check them again.

### Try a whole codebase on your computer

Like `firebase emulators:start`, with Flyerbase behind it. It needs your codebase compiled and with its
`node_modules`, the kit built (`npm ci && npm run build`, first in `sdk/web` and then in this folder), and the
[`flyerbase` and `flyerbase-emulator`](../../docs/local-stack.md) programs in your `PATH`. In this folder:

```sh
flyerbase rules import -out ~/acme/rules ~/acme/firestore.rules
node dist/src/emulate-main.js ~/acme/functions -- -firestore-ruleset ~/acme/rules
```

If functions start with files, name the default bucket and what it is called on Flyerbase:

```sh
FIREBASE_CONFIG='{"storageBucket":"acme.appspot.com"}' node dist/src/emulate-main.js ~/acme/functions \
  --bucket acme.appspot.com=uploads -- -rules rules -types orders=Order
```

It starts a program for each function, and says `ready` once all of them answer. What a function prints has
its name before it. Ctrl-C ends everything.

| What | Where | In the app |
|---|---|---|
| Calls | `127.0.0.1:5001` (`--calls`) | `connectFunctionsEmulator(functions, "127.0.0.1", 5001)` |
| Documents | `127.0.0.1:8080` (`--firestore`) | `connectFirestoreEmulator(db, "127.0.0.1", 8080)` |
| Files, queues and topics | `http://127.0.0.1:8090` | Flyerbase's own APIs |
| Sign-in | `http://127.0.0.1:8099` (`--auth`) | [the Auth API](../../docs/local-stack.md#sign-in), not Firebase's |

- What is after `--` goes to `flyerbase-emulator`. It needs a ruleset: an imported one, or your own with
  `-rules` and `-types`. Files, queues and topics need your own: with an imported one they are refused.
- Documents, files, messages, tasks, schedules and users start their functions, with the filters and tries that
  they get on a cluster. `getFirestore()` and `event.data.ref` reach these documents.
  For files, users, tasks and topics, change the imports as on a cluster, such as
  [for files](#read-and-write-files).
- It reads `.env`, then `.env.local` (`--environment` for another), and secrets from `.secret.local`.
  Addresses of a real environment in them, such as `FLYERBASE_FIRESTORE_URL`, don't count here.
- `FUNCTIONS_EMULATOR` is `true`, as with Firebase's emulator.

What differs from a cluster:

- The rules don't hold for a function's documents: here it is an admin.
- Each function is a process of its own. All of them start again when a `.js`, `.mjs`, `.cjs` or `.json` file of the
  codebase changes, so `tsc --watch` beside it is enough for TypeScript. An event that comes in that
  moment may fail. For a new function, another trigger or option, or a changed `.env`, start the command again.
- Somebody whom `_emulator/signIn` names isn't new to `onCreate` and `onUserCreated`. Somebody who signs in
  anonymously is.
- Blocking functions run, but the Auth API asks them only if you set them under `hooks` in an `-auth-config` file.

### Deploy a whole codebase

`firebase deploy --only functions` finds every function that a codebase exports, with its
trigger and options. `codebase-main.js` does the same and writes a `Function` for each:

```sh
docker build -t ghcr.io/acme/functions . && docker push ghcr.io/acme/functions
node dist/src/codebase-main.js ~/acme/functions --codebase shop --environment prod \
  --image ghcr.io/acme/functions@sha256:... > functions.yaml
flyerbase functions deploy -namespace fb-acme-prod -codebase shop -dry-run functions.yaml
flyerbase functions deploy -namespace fb-acme-prod -codebase shop functions.yaml
```

The image is the [one above](#run-a-firebase-function-as-it-is), with the app in `/app`
(`--app` for another place). It is built once: each `Function` names its own export in
`args`. What the last command does is in
[Deploy a whole codebase](../../docs/functions.md#deploy-a-whole-codebase): with `-prune` it
deletes the functions that the code no longer exports.

#### Build it on the cluster

Instead of building the image yourself, say where the code is. A controller with a
[registry](../../docs/functions.md#the-registry) builds it with Cloud Native Buildpacks, once
for all functions:

```sh
node dist/src/codebase-main.js ~/acme/functions --codebase shop --environment prod \
  --git https://github.com/acme/app --revision "$(git -C ~/acme rev-parse HEAD)" --path functions > functions.yaml
```

- The app needs [the kit](#install-the-kit) among its dependencies, and has to be installed and
  compiled where you run this. `--archive URL` takes a `.tar.gz` in place of a repository, and
  `--git-secret` names the Secret for a private one.
- `--path` is the app's folder in the repository, and only this is built. For an app that needs
  files outside it, such as `../shared` or npm workspaces, add `--whole-source`: the build then
  starts at the repository's root.
- A `build` script in `package.json` runs in the build. `--build-env NAME=VALUE` gives the
  buildpacks other settings. `engines.node` chooses the version of Node.
- The Node buildpacks need a `start` script in `package.json`, as `firebase init` writes it, or
  a file `index.js`, `server.js`, `app.js` or `main.js`. The functions don't run it.
- `.env` files are read where you run this, so they needn't be in the repository.

**Names.** `placeOrder` is the Function `place-order`, `sendSMS` is `send-sms`, `old_name` is
`old-name`, and `cleanUp` in the exported group `admin` is `admin-clean-up`. Two exports that
would get one name are refused, and so is a name longer than 63 characters. The export's
own name stays in the annotation `flyerbase.dev/export`.

Callers go on using the names that they know. `onRequest` and `onCall` functions are served
under the name that Firebase gives them, `/functions/placeOrder` and
`/functions/admin-cleanUp`, beside the one of the `Function`
([Public functions](../../docs/functions.md#public-functions)). So the app changes one line,
`getFunctions(app, "https://api.example.com/functions")`, and its `httpsCallable(functions, "placeOrder")`
stays. A webhook's sender needs the new host.

| In the code | On the `Function` |
|---|---|
| `memory`, `cpu` (a number) | `resources.limits` |
| `timeoutSeconds` | `timeout` |
| `minInstances`, `maxInstances`, `concurrency` | `scaling`, with `concurrency: 1` for a function of the 1st generation |
| `secrets` | `env`, each from its key in the Secret `{codebase}-secrets` (`--secret`): [`flyerbase functions secrets set`](../../docs/functions.md#secrets) saves them there |
| `serviceAccount` | `serviceAccountName`, the part before the `@` |
| `invoker` of `onRequest` and `onCall` | `http.public`, unless it names somebody, and `http.name` with the name for callers |
| the document's path and `database`, the bucket (`--bucket acme.appspot.com=uploads` for another name, which one with dots or underscores needs), the schedule and its `timeZone` | `trigger`. `env` tells [`getStorage()`](#read-and-write-files) of the kit the buckets' names |
| `retry` | without it one try (`delivery.maxDeliver: 1`), as on Firebase; an event that fails is a [dead letter](../../docs/functions.md#dead-letters) then, which you can send again |
| `retryCount`, `minBackoffSeconds`, `maxBackoffSeconds`, `maxDoublings` of a schedule | `delivery` |
| `onTaskDispatched` | `trigger.task`, with a queue that has the name of the `Function`: `resizePhoto` takes the tasks of `resize-photo` |
| `onMessagePublished` | `trigger.topic`, with the topic's name. Its publishers [change one import](../../docs/migrating-from-firebase.md#move-a-pubsub-topic) |
| `auth.user().onCreate`, `onDelete`, `onUserCreated`, `onUserDeleted` | `trigger.user`, with `created` or `deleted` |
| `beforeUserCreated`, `beforeUserSignedIn` | no trigger: the program says what to [set in the Auth API](#run-a-blocking-function) |
| `retryConfig` of a task queue | `delivery.maxDeliver`, 3 without `maxAttempts` as on Firebase, and `delivery.backoff` |
| `rateLimits` of a task queue | `delivery.maxInFlight` and `delivery.rateLimit`. The rate is for each replica of the dispatcher |

It says on the error output which options have no counterpart, such as `region`, `vpcConnector`
and `ingressSettings`. Schedules can be five cron fields or words, such as `every 5 minutes`,
`every monday 09:00`, `1,15 of month 09:00`, `every 6 hours synchronized` or
`every 1 hours from 08:00 to 16:00`. Two kinds are refused, since no cron line says them: the
`2nd monday` of a month, and a window such as `every 5 minutes from 10:00 to 14:00`, whose start
at 14:00 is alone in its hour. End that one at `13:59`.

**Environments.** The variables of the codebase's `.env` and `.env.prod` (`--environment
prod`) go to every function, and parameters such as `defineInt("MIN_INSTANCES")` get their
values from them. A parameter that isn't there has its `default`, in the options and in the
function's environment, and the program says which. One with neither stops it, where Firebase's
CLI would ask. The [variables of `onCall` functions](#call-it-from-your-app), such as
`FLYERBASE_ISSUER`, belong there too. Both files end up readable in the `Function`, so keep passwords in secrets.
`--leave-out cleanUp` makes no function for an export.

The mirrors of this kit (`mirrorDocuments`, `mirrorCollections`, `mirrorDatabase`, `mirrorObjects`)
copy out of Firebase, so they stay there. The program says so and makes no `Function` for them.

If an export can't run on Flyerbase, such as one that hears of changes in the
Realtime Database, the program names each and writes nothing. `--leave-out` goes on without them.

`onRequest` functions run with a program of their own, `run-request-main.js`, which gives the
function Express's request and response with `req.rawBody`, as Cloud Functions does.

#### Check who calls an `onRequest` function

`verifyIdToken` of `firebase-admin/auth` knows only Firebase's tokens. Code that calls it, such as
an Express app's middleware, takes the kit's in its place, which knows Flyerbase's too:

```ts
import { verifyIdToken } from "@flyerbase/firebase-bridge/auth";

const user = await verifyIdToken(req.headers.authorization?.split("Bearer ")[1] ?? "");
if (user.admin) console.log(user.uid, user.email);
```

- It reads the [variables of `onCall` functions](#call-it-from-your-app): `FLYERBASE_ISSUER` and
  `FLYERBASE_AUDIENCE`, and `FLYERBASE_FIREBASE_PROJECT` for an app that keeps Firebase Authentication.
  It works in any server on Node.js, and with `require` from Node.js 22.12 on.
- Custom claims, `firebase.sign_in_provider`, `user_id` and `uid` are where Firebase has them, for both tokens.
- A token that isn't good is a `TokenError` with the code `auth/id-token-expired` or
  `auth/argument-error`, as in Firebase. With `auth/keys-unavailable` the keys can't be had: answer 503, not 401.
- Tokens of agents and workloads are refused, since they are of no person who signed in.
- It doesn't know whether somebody was disabled or signed out since. `verifyIdToken(token, true)`, which
  asks for that, is an error: [ask the Auth API](../../docs/auth-api.md#checking-a-token-in-your-own-server).

#### Look after users from server code

`getAuth()` of `firebase-admin/auth` goes on changing the users of the Firebase project. Once people sign in through
Flyerbase, nobody notices what it changes there. Import the kit's in its place, which calls the
[Auth API](../../docs/auth-api.md#managing-users-from-a-server):

```ts
import { getAuth } from "@flyerbase/firebase-bridge/auth";

const user = await getAuth().getUserByEmail("ann@example.com");
await getAuth().setCustomUserClaims(user.uid, { ...user.customClaims, plan: "pro" });
```

These calls take and answer what Firebase's do, with its error codes, such as `auth/user-not-found`:
`getUser`, `getUserByEmail`, `getUsers`, `listUsers`, `createUser`, `updateUser`, `deleteUser`, `deleteUsers`,
`setCustomUserClaims`, `revokeRefreshTokens`, `generateSignInWithEmailLink`, `generatePasswordResetLink` and `verifyIdToken`.

It needs `FLYERBASE_AUTH_URL`, the address of the Auth API, and calls it with the function's own token. Give that
identity the role `admin` in the Auth API's [config](../../docs/auth-api.md#config), and only to functions that need it:

```json
{"name": "members", "workload": "system:serviceaccount:acme:members", "roles": ["admin"]}
```

`members` is the function's `serviceAccountName` here. In another server make a `new Auth({ url, token })`, where `token`
is a function that gives an admin workload's token.

What differs:

- **Roles.** A user of Flyerbase has `roles` beside the claims. `user.roles` shows them, and `setCustomUserClaims` leaves them alone.
- **`phoneNumber`, `photoURL`, `multiFactor` and `providerToLink`** in `createUser` or `updateUser` are an error, since the
  Auth API can't set them. Nor is there `importUsers`, `getUserByPhoneNumber` or `createSessionCookie`.
- **`createCustomToken`** is an error, since no client can sign in with one. `mintToken(uid, { claims })` gives
  [the user's token itself](../../docs/auth-api.md#tokens-that-a-server-mints), which lasts 15 minutes at most.
- **`metadata.lastSignInTime`** is always `null`, and `providerId` is the provider's issuer, but for `google.com` and `apple.com`.
- **`updateUser` with `disabled` and something else** is two changes, and `deleteUsers` deletes one after the other.
- **Passwords** need [the Auth API's own](../../docs/auth-api.md#email-and-password) to be on.

### All functions of an app in one program

`run-app-main.js` serves all `onCall` and `onRequest` functions of an app at once, each at `/{name}`. The Environment
controller uses it for the [functions of an app](../../docs/projects.md#functions-of-an-app). Its one argument is
the packed folder: a JSON object of the files' texts by name, in gzip. Functions with another trigger aren't served,
and the log says so at the start.

## Reverse bridge

When a slice's writes flip to Flyerbase, the reverse bridge writes each of
its document changes back to Firestore, so old app builds keep seeing
current data ([6. Flip writes](../../docs/migrating-from-firebase.md#6-flip-writes)).

```ts
import { FirestoreMirror, ReverseBridge } from "@flyerbase/firebase-bridge";

const bridge = new ReverseBridge({
  db, // signed in as the firebase-bridge workload
  firestore: new FirestoreMirror({ firestore: getFirestore(), conflicts: db }),
});
await bridge.handle(event); // a document.v1.* CloudEvent
```

- `FirestoreMirror.apply` uses the same rule. The document and its ledger
  entry (`_mirror/{hash}` in Firestore) commit in one Firestore transaction.
  A document an old build wrote has its own `updateTime`, so a Flyerbase
  change wins only if it is later. Losing changes go to Flyerbase's
  `_mirror_conflicts`, on the log with their author.
- Changes by the `firebase-bridge` workload are echoes of the forward bridge
  and are dropped. Register the reverse bridge's Google service account as
  that workload too, and put its Firestore identity in the forward bridge's
  `ignoreOrigins`.
- Flyerbase writes made by new builds are not in the Flyerbase ledger, so
  the forward bridge would treat them as newer than anything. The reverse
  bridge therefore adopts each one into the Flyerbase ledger with the
  event's time. If Firestore already holds a later write, it copies that
  value back to Flyerbase through the rule, for the case where the forward
  bridge delivered it before the adoption. Either way both sides end at the
  later write.
- A native Firestore delete leaves no commit time in Firestore. Its time
  reaches Flyerbase with the forward bridge, which keeps the latest one in the
  ledger entry's `sourceDeleted`, even when the delete loses. The reverse
  bridge orders late changes against it:
  - a change older than the delete is a conflict, and a later one wins;
  - while the time is not known, a change to a document that Firestore had
    and that is now missing is **blocked**: Firestore is left as it is,
    `handle` throws a `BlockedError`, and the server answers 503 with
    `Retry-After: 60`. The next delivery after the forward bridge has mirrored
    the delete settles it;
  - a document that was created and deleted in Firestore before either bridge
    ran leaves no trace, so a change can still land there. When the forward
    bridge delivers that delete, the reverse bridge deletes the document again.
- `updateTime` tells a native write from a mirrored one, so a document that was
  deleted and written again with the same data counts as the newer write.
- A document event's type map turns its data back into value types, and
  `values` (firebase-admin's `Timestamp` and `GeoPoint` constructors and
  `FieldValue.vector`, which `reverse-main.ts` passes) writes them to Firestore as Firestore types;
  bytes become a Buffer and references a document reference.
  `toFirestore(path, data)` replaces that conversion. It must undo
  `toFlyerbase`, or the hashes on the two sides never match.

As a Flyerbase Function: [deploy/reverse-function.yaml](deploy/reverse-function.yaml)
runs [src/reverse-main.ts](src/reverse-main.ts) from the backfill's image,
with one Function per document pattern of the slice. `reverseServer` takes
binary-mode CloudEvents. It answers 204 when an event is handled, 400 for an
event that is not a document event, 503 for a blocked change, and 500 when the
dispatcher should deliver again.

### Atomic groups on the way back

By default each event writes one document, so a reader of Firestore can see part
of a Flyerbase batch or transaction. With `atomicGroups: true`
(`REVERSE_ATOMIC_GROUPS=true`) each event also writes every document that belongs
with its own:

- The bridge asks Flyerbase's log for the commits of the document that Firestore
  doesn't have yet (`GET /v1/transactions`), then for those of the other
  documents in them, and so on. It writes all of those documents, as Flyerbase
  has them now, in one Firestore transaction with their ledger entries. The
  entry keeps the document's `version`, where the next search starts.
- It waits for no other event. A second trigger pattern, a duplicate, a restart
  and any order of delivery give the same result, and the group's other events
  come out as duplicates.
- `include` (`REVERSE_COLLECTIONS` for the entry point) limits the documents to
  those the slice mirrors back. The bridge's own collections never count. Give
  every included document a Function, since its event also brings Flyerbase's
  ledger up to date.
- Each document is still decided under the rule. One that has a later write in
  Firestore keeps it. One that waits for the time of a delete holds the whole
  group back, as a [blocked change](#blocked-changes).
- At most 500 documents (`maxReverseGroupMembers`) are written at once. Groups that
  hang together and hold more are recorded as `too_large`, and one whose other
  documents the log no longer names as `unproven`. Nothing of it is written,
  `handle` returns `"blocked"`, and the event isn't delivered again.

Such a record is at `_mirror_conflicts/group-reverse-{id}`. `outstandingGroups` lists
it, and the [cutover check](#cutover-check) counts it as unsettled, so look there
before you roll a slice back to Firestore. `bridge.replay(id)` applies it from the
current state. `bridge.replay(id, { split: true })` uses as many transactions as
it takes and accepts what the log has lost, so do it while no old build reads
the slice.

### Blocked changes

A blocked change has a record in `_mirror_conflicts` with `heldTime`
`"unknown"`, at an id that starts with `blocked-`. It goes away when the change
is settled, so a record that stays needs a look:

- The forward bridge must be running for as long as the reverse bridge is.
  If its trigger is off or failing, turn it on and let its retries run: the
  blocked change follows by itself.
- After `maxDeliver` attempts the dispatcher sets the event aside. Once the
  delete is mirrored, send it again with
  [`flyerbase functions resend`](../../docs/functions.md#dead-letters).
- If the delete's trigger is lost for good, write the document in Firestore
  as it should be, or delete it again after writing it. Either gives the
  forward bridge a new event.

## Export the users

`firebase auth:export` leaves out accounts at OIDC and SAML providers. This writes
the same file with them, for [`flyerbase users import`](../../docs/auth-api.md#importing-users):

```sh
GOOGLE_CLOUD_PROJECT=acme-prod node dist/src/users-main.js users.json
```

It lists the users through the Admin SDK with your
[application default credentials](https://cloud.google.com/docs/authentication/application-default-credentials).
To have the password hashes in the file, these need the permission
`firebaseauth.configs.getHashConfig`. Only you can read the file. Delete it after the import.

## Rules for the bridge's collections

The bridge writes `_mirror`, `_mirror_conflicts`, `_mirror_backfill` and
`_mirror_parity` besides the mirrored collections. Each needs an entity type
in the project's schema and the bridge policy. [test/rules](test/rules) has
both, to copy from. If you copied the schema before `MirrorEntry` had
`sourceDeleted`, add that field.

## Development

```sh
(cd ../../sdk/web && npm ci && npm run build)
npm ci
FLYERBASE_TEST_PG=postgres://... npm test
```

Without `FLYERBASE_TEST_PG` only the rule tests run. `FLYERBASE_EMULATOR` can
name a built `flyerbase-emulator`; otherwise the tests `go run` it.
