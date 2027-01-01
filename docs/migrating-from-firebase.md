# Migrating from Firebase: the strangler fig

How to move a live Firebase app to Flyerbase one slice at a time, with no big
bang cutover and a way back at every step. There is an animated, interactive
version of this guide at [flyer-base.com/migrate](https://flyer-base.com/migrate/).

A strangler fig grows around a host tree until it can stand on its own. The
migration does the same: Flyerbase grows around the Firebase project, takes one
responsibility at a time, and Firebase is removed only when nothing leans on it.

**Status.** Flyerbase is pre-alpha. This guide is the migration architecture.
Everything it asks of Flyerbase itself runs today unless marked otherwise. Of
the pieces that connect the two systems, the forward and reverse bridges
for documents, the Storage mirror and its return copy, the backfill, the parity check and the URL rewrite
are built in [`migrate/firebase-bridge`](../migrate/firebase-bridge/README.md),
and the app seam in [`@flyerbase/web-firestore`](../sdk/web-firestore/README.md).
What is left is listed in [What still has to be built](#what-still-has-to-be-built).

## Why Firebase needs its own strangler pattern

The textbook strangler fig puts a proxy in front of the old system and moves
routes behind it. Firebase does not allow that:

- Clients talk straight to Google endpoints with proprietary protocols. You
  cannot put your own proxy in front of Firestore listeners.
- Mobile apps are not redeployed, they are replaced one user at a time. Old
  builds keep writing to Firebase for months after you ship a new one.
- Firestore triggers are at least once and unordered, so a naive copy of
  changes can apply an old write over a new one.

So the pattern has three parts instead of one proxy:

| Part | Where it lives | What it does |
|---|---|---|
| **Seam** | In the app, one data-access module | Decides per feature and per cohort whether a call goes to Firebase or to Flyerbase. Driven by a flag, so a rollback is a flag flip, not an app release. |
| **Edge** | Envoy Gateway in the cluster | The facade for everything that is plain HTTP: HTTP and callable functions, hosting rewrites, webhooks. Weighted routes move traffic between Cloud Functions and Knative. |
| **Bridge** | A workload between the two systems | Copies changes from Firebase into the Flyerbase event log, and later from the log back to Firebase, so both sides stay whole while clients are split between them. |

## Architecture

```mermaid
flowchart LR
  subgraph Clients
    NEW[New app builds]
    OLD[Old app builds]
  end

  SEAM{{Seam in the app, flag driven}}
  EDGE{{Envoy Gateway}}

  subgraph Firebase["Firebase project"]
    FAUTH[Authentication]
    FS[(Firestore)]
    FFN[Cloud Functions]
    FST[(Cloud Storage)]
    FRC[Remote Config]
  end

  subgraph Bridge["Bridge"]
    FWD[Forward: Firebase to log]
    REV[Reverse: log to Firebase]
    PAR[Backfill and parity check]
  end

  subgraph Flyerbase["Flyerbase on Kubernetes"]
    AUTH[Auth API and Keycloak]
    DAPI[Data API]
    LOG[(Event log, NATS JetStream)]
    PROJ[(Projections, Postgres)]
    FN[Functions on Knative]
    SAPI[Storage API]
    CFG[Config API and flagd]
  end

  OLD --> Firebase
  NEW --> SEAM
  SEAM -->|not moved yet| Firebase
  SEAM -->|moved| EDGE
  EDGE --> AUTH
  EDGE --> DAPI
  EDGE --> SAPI
  EDGE --> CFG
  EDGE -->|weighted| FN
  EDGE -->|weighted| FFN
  FS -->|document triggers| FWD
  FST -->|object triggers| FWD
  FWD --> DAPI
  DAPI --> LOG
  LOG --> PROJ
  LOG --> FN
  LOG --> REV
  REV --> FS
  REV --> FST
  FAUTH -.->|ID token, exchanged| AUTH
  PAR -.-> FS
  PAR -.-> PROJ
```

Three things make this safe:

1. **Each slice has one system of record at a time.** A slice is a collection
   group, a bucket prefix, a function or a flag set. The other system holds a
   copy that the bridge keeps current.
2. **Identity moves first and stays the same.** A user has the same uid on both
   sides from the first day, so rules, document paths and ownership fields never
   have to be rewritten.
3. **Every move is a rollout, not a deploy.** Shadow first, then a small
   cohort, then everyone, with a check that can stop it. That is what Flyerbase
   adds over Firebase ([rollouts](rollouts.md)), and the migration leans on it.

## The stages

Each stage leaves production in a state you could stay in for weeks. None
needs the next one to be safe.

| Stage | What changes | System of record | Way back |
|---|---|---|---|
| 0. Today | Nothing | Firebase | |
| 1. Seam and edge | The app gets its seam, the cluster gets Flyerbase. No traffic moves. | Firebase | Remove the seam |
| 2. Federate identity | Firebase ID tokens are exchanged for Flyerbase tokens. Same uid. | Firebase | Stop exchanging |
| 3. Mirror | Forward bridge and backfill fill the event log. Candidate rules run in shadow. | Firebase | Turn the bridge off |
| 4. Move triggers and functions | Event functions run from mirrored events, HTTP functions get weighted routes. | Firebase for data | Re-enable the Firebase function |
| 5. Flip reads | A growing cohort reads from Flyerbase. Writes still go to Firebase. | Firebase | Flag to 0 percent |
| 6. Flip writes | Slice by slice, writes go to Flyerbase. The reverse bridge keeps Firebase current for old builds. | Flyerbase, per slice | Flag back, Firebase is still current |
| 7. Cut over identity | Keycloak becomes the identity provider. Sessions survive. | Flyerbase | [Bring the users back](#going-back-to-firebase-authentication), until the Firebase project is deleted. New passwords are set anew. |
| 8. Retire | Old builds are below the floor. Bridges off, Firebase read-only, then removed. | Flyerbase | Before deletion only |

### 1. Seam and edge

Put every Firebase SDK call behind one module in the app. It is a refactor
with no behaviour change, and it is the only app change that has to ship
before anything can move.

```ts
// data.ts: the only file that imports firebase/firestore or @flyerbase/web.
import { flags } from "./flags";

export function posts() {
  return flags.boolean("fb.posts.read", false)
    ? flyerbase.collection("posts")     // @flyerbase/web
    : firestoreAdapter("posts");        // same surface over firebase/firestore
}
```

The [web SDK](../sdk/web/README.md) has
the Firestore shape (`collection`, `doc`, `where`, `orderBy`, `onSnapshot`,
`runTransaction`), so the adapter is thin:
[`@flyerbase/web-firestore`](../sdk/web-firestore/README.md) provides it,
with a `seam` that picks the store per slice from `fb.{slice}.read` and
`fb.{slice}.write`. Serve the flags from Remote Config
for now. They move to OpenFeature in stage 6.

In the cluster, install Flyerbase with the Helm chart and expose it through
[the edge](edge.md). Build numbers matter from here on: record the first build
that has the seam, because every build before it is an "old build" that can
only ever talk to Firebase.

### 2. Federate identity

Firebase Authentication stays the identity provider. A Firebase ID token is a
standard OIDC token (issuer `https://securetoken.google.com/{project}`,
audience the project id), so the [Auth API](auth-api.md) can trust it as an
upstream:

```json
{"upstreams": [
  {"issuer": "https://securetoken.google.com/acme-prod", "audience": "acme-prod",
   "kind": "user", "preserveSubject": true}
]}
```

The seam exchanges the Firebase ID token at `POST /v1/token` (token exchange,
RFC 8693) and gets a Flyerbase token and refresh token. With
`preserveSubject` the Flyerbase uid is the Firebase uid.

- **Custom claims.** A `beforeUserSignedIn` [blocking hook](auth-api.md#blocking-hooks)
  looks the user up with the Firebase Admin SDK and returns its custom claims
  as `roles` and `claims`.
- **Anonymous users.** They exchange like anyone else and keep their uid. The
  Flyerbase token is anonymous while `firebase.sign_in_provider` is
  `anonymous`. When the user links a provider in Firebase, the next exchange
  marks them upgraded.
- **Why first.** Nothing else can be tested without a principal, and this
  stage is invisible to users.

A Firebase uid that already belongs to another Flyerbase user is refused with
409 `uid_already_in_use`. See [keeping upstream uids](auth-api.md#keeping-upstream-uids).

### 3. Mirror

Firebase is still the system of record. The goal is a complete, current copy
of the data in the Flyerbase log, and proof that it is complete.

**Forward bridge.** 2nd gen Cloud Functions on
`onDocumentWrittenWithAuthContext`, one for each collection of a
[list](../migrate/firebase-bridge/README.md#cloud-functions) or one for the whole
database, forward each change to the
[Data API](data-api.md) as the workload `firebase-bridge`. Storage objects are
forwarded the same way from `onObjectFinalized` and `onObjectDeleted`
([Cloud Storage](../migrate/firebase-bridge/README.md#cloud-storage)).

Firestore triggers can arrive twice and out of order, so the bridge never
applies a change blindly. One rule covers both directions and every race:
**a mirrored change is applied only if it was committed later than the value
the target holds.** The comparison uses the original commit times, which
travel with mirrored writes in a ledger entry per document.

```text
on change(path, data, time, origin):
  held = commit time of the value the target holds for path
         # the ledger's time if the bridge wrote it, the document's own otherwise
  if time <= held:
    record a duplicate, or a conflict if the data differs
    return
  commit [write path = data, ledger(path) = {time, origin}]
         only if path and ledger are unchanged since they were read   # else retry
```

On the Flyerbase side the document and its ledger entry (`_mirror/{hash(path)}`)
commit in one [transaction](data-api.md#batches-and-transactions)
([`migrate/firebase-bridge`](../migrate/firebase-bridge/README.md) implements the
rule). On the
Firestore side the reverse bridge uses a Firestore transaction.

**Backfill.** A Kubernetes Job pages through each collection in document id
order and sends every document through the same rule
([backfill](../migrate/firebase-bridge/README.md#backfill)). Start the bridge before
the backfill. Because both use the ledger, they can overlap and the newest
write always wins.

**Parity.** A parity job compares counts and content hashes per collection
between Firestore and the live projection, and reports the paths that differ
([parity](../migrate/firebase-bridge/README.md#parity)). It skips documents
changed inside the bridge's lag window and reads every difference again after
it, so writes in flight are not reported. It looks through both databases, so it also
finds documents that only one of them has, below deleted parents too. A report that is
not `complete` could not list everything and proves nothing about the rest. Do not go
further until it has reported zero, and complete, for several days of real traffic.

**On your computer first.** The backfill and the parity check also run against
`flyerbase-emulator`, with your real documents and no cluster
([how](../migrate/firebase-bridge/README.md#try-the-copy-on-your-computer)).

**Rules.** `flyerbase rules import` takes [`firestore.rules`](rules-firestore.md) and
[`storage.rules`](rules-storage.md) as they are, and reports each rule that it can't translate. With
imported rules the bridge needs no policy, since they let your project's workloads in, as
Firebase lets the Admin SDK. Or write Cedar by hand, collection by collection
([rules](rules.md), with a worked Storage example in [storage](storage.md#rules)). Then
the bridge gets its own narrow policy:

```cedar
@id("bridge-mirror")
permit (
  principal is Workload,
  action in [Action::"get", Action::"list", Action::"create", Action::"update", Action::"delete"],
  resource
)
when { principal.roles.contains("firebase-bridge") };
```

No client reads from Flyerbase yet, so the client rules cannot be tested with
live traffic. Record real requests on the Firebase side (the seam can log path,
operation and uid), and run them through
[`flyerbase-rules diff`](rules.md#replay-diff) to see each decision the Cedar
rules would make differently. Rules that you import can be compared with
Firestore itself:
[`flyerbase rules replay`](rules-firestore.md#compare-with-what-firestore-says)
names each request where the two don't agree.

### 4. Move triggers and functions

Mirrored writes are events on the Flyerbase log like any other, so an event
function can move before its data does.

- **Event functions.** Deploy the function as a [Function](functions.md) with a
  document trigger. Deliver to it as a [dry run](functions.md#dry-run) first: it
  reports the writes it would make and makes none. When those match what the
  Firebase function did, disable the Firebase function and make the Flyerbase
  one live. One function has one live side at any time, so no side effect
  happens twice.
- **Without a rewrite.** The bridge kit
  [runs a function as it is](../migrate/firebase-bridge/README.md#run-a-firebase-function-as-it-is)
  if it is made with `firebase-functions`, for documents, files, users, topics, tasks, schedules or
  calls. It can't make a dry run: switch such a function from
  one side to the other.
  Before you have a cluster, [try the whole codebase on your
  computer](../migrate/firebase-bridge/README.md#try-a-whole-codebase-on-your-computer).
- **Where its writes go.** While Firebase is the system of record for a
  collection, a moved function still writes to Firestore with the Admin SDK.
  When that collection flips in stage 6, set `FLYERBASE_FIRESTORE_URL` on a function that the bridge kit runs, and
  the same code [writes to Flyerbase](../migrate/firebase-bridge/README.md#read-and-write-documents). Or rewrite it for
  the Data API.
- **HTTP and callable functions.** Make each one a
  [public function](functions.md#public-functions). It gets an address, a timeout
  and request limits of its own. Then have its callers use the new address, or split
  the traffic of an address of yours [between both sides](#split-an-http-function).
- **Scheduled functions and task queues.** [Schedules](functions.md#schedules)
  and [task queues](functions.md#task-queues) have direct counterparts. Move a
  schedule by disabling it on one side and enabling it on the other.
- **Work of more than 10 minutes.** An `onRequest` function with a long timeout, or a
  Cloud Run job, becomes a [job](jobs.md): a container that runs to its end, for up to a
  day, with an event when it has ended.
- **A whole codebase.** The kit makes a `Function` of each function that the code
  exports, with its trigger and options, and one command deploys them
  ([Deploy a whole codebase](../migrate/firebase-bridge/README.md#deploy-a-whole-codebase)).

**Is the state mirror enough?** The mirror brings each document to its latest state,
and can skip a state in between when triggers run out of order.

| The function | Use |
|---|---|
| Works from the document's current state: a search index, a cache, an aggregate that is computed anew | The mirrored document's own events |
| Acts on a change: mail on approval, a payment, an audit line, a counter that adds up | The [feed of every write](../migrate/firebase-bridge/README.md#every-transition), with its `key` for idempotency |
| Needs changes from before the feed began | Neither: export that history from where it was kept |

Move a function of the second kind at a boundary in time, as described there. Then
check that nothing is missing and nothing was done twice.

Mirrored events carry the bridge as their author, not the end user. A function
that needs the original uid, commit time or event id asks
[`sourceOfEvent`](../migrate/firebase-bridge/README.md#where-a-change-came-from).
It answers for that very change, not for the latest one, and says so when nobody
knows. The `key` it returns is the same on Firebase and on Flyerbase: use it as the
idempotency key of side effects while both sides exist. Don't read the ledger
for this: it has the document's latest writer.

### 5. Flip reads

Before each slice, pause its writes for a moment and run the
[cutover check](../migrate/firebase-bridge/README.md#cutover-check). The periodic parity
job skips documents that have just changed, so its zero doesn't say that all were
compared. The check does, and only `verified` is a reason to go on. Run it again before
the slice's writes flip.

Turn on `fb.{slice}.read` for staff, then 1, 10, 50 and 100 percent. The seam
reads and listens through Flyerbase. Writes still go to Firestore and arrive
through the bridge.

The gap between a write and its mirrored copy is the bridge lag, normally
under a second. A user must still see their own write at once:

- the seam keeps a pending write in its local cache until the mirrored copy
  arrives, the way both SDKs already do for offline writes; or
- flip reads and writes for the slice together, for the same cohort, and skip
  this stage. That is the better choice for data a user edits and re-reads
  immediately. Read-mostly data (catalogues, feeds, profiles of other users)
  benefits most from a read-only stage.

**Related documents.** A Firestore transaction or batch often changes
documents in more than one collection, such as an order and the stock it
takes. Each document has its own trigger, so without help the bridge applies
them one at a time, and a reader on Flyerbase can see the order without the
stock change for the length of the bridge lag. There are two ways to keep
them together:

- **Move related collections as one slice** and flip their reads and writes
  together, skipping this stage, as above. Once writes go to Flyerbase its
  batches and transactions are atomic. This is the default for collections
  that are written together.
- **Record transaction groups.** Turn on `recordGroups` in the seam's
  Firestore adapter. Each batch or transaction that changes two or more
  documents then also writes a manifest, `_mirror_txn/{id}`, in the same
  commit. The forward bridge, given a group source, finds the manifest by the
  change's commit time, reads the other members from Firestore and applies
  them all in one Flyerbase transaction. The first member's trigger applies
  the group and the others come out as duplicates
  ([transaction groups](../migrate/firebase-bridge/README.md#transaction-groups)).
  Server code that writes Firestore with the Admin SDK adds the same
  manifest with `groupManifest`. One group holds up to 249 mirrored documents;
  a larger commit is refused before it is written.

A member written again before the group is mirrored is left to its own
trigger, since the transaction's value of it is already replaced. Until that
trigger runs, a reader can see the rest of the group without it. With
`strictGroups: true` the bridge publishes the whole group in Firestore's
current state instead, together with every group it hangs together with, and
records what it can't publish whole. A write that bypasses the seam, such as one from an old build, has no manifest and
is mirrored on its own.

Keep `S = 1` [commit log shards](adr/0013-commit-log-sharding.md) while the
bridge runs. The bridge commits each document with its ledger entry in
`_mirror`, a different top-level document, and a transaction across shards is
rejected today. If the database must be sharded, nest related data under one
top-level document so a group stays in one shard, and expect the bridge to
need the cross-shard decision in ADR-0013 first.

Client rules now see real traffic. Run new rule revisions in
[shadow, then canary](rules.md#shadow-and-canary-rulesets).

### 6. Flip writes

This is the stage where a slice changes its system of record. Do it one slice
at a time, smallest and least connected first.

1. Deploy the **reverse bridge** for the slice: a Function triggered by its
   document events that writes each change to Firestore with the Admin SDK
   ([reverse bridge](../migrate/firebase-bridge/README.md#reverse-bridge)).
2. Turn on `fb.{slice}.write` for a cohort. New builds in the cohort write to
   the Data API. Everyone else, and every old build, still writes to Firestore.
3. Grow the cohort to 100 percent of new builds.

Pages stay open for days, and devices come back after weeks. Use the seam's
[`liveSeam`](../sdk/web-firestore/README.md#long-lived-pages), so that references and
listeners follow the flags, and once the last cohort has moved, **fence** the
slice in Firestore's Security Rules: only the server can keep a client out that has not
heard of the switch. For a rollback, fence it in the Cedar rules before you allow writes in
Firestore again.

Both bridges run at once, so they must not feed each other:

| Change arrives at | Made by | Bridge does |
|---|---|---|
| Forward bridge | A user (`authType` is not the bridge's service account) | Mirrors it to Flyerbase |
| Forward bridge | The reverse bridge's service account | Drops it: an echo |
| Reverse bridge | A user, function or agent | Mirrors it to Firestore |
| Reverse bridge | Workload `firebase-bridge` | Drops it: an echo |

**Conflicts.** An old build and a new build can change the same document
within the bridge lag. Both bridges compare the same two commit times, so both
reach the same answer and the later write wins on both sides, as it does
between two Firestore clients today. Unlike Firestore, the losing write is not
gone without a trace: the bridge records the conflict on the log with its author, time
and hash. A write made in Firestore can be read back in full if the forward bridge
keeps [the feed](../migrate/firebase-bridge/README.md#every-transition). One made on
Flyerbase is in the log. The two systems' clocks can differ by
milliseconds, so "later" is only that precise. For documents where that is not
good enough (balances, counters, inventory), raise the minimum build first so
that only one side can write them.

**Transactions.** Old builds read Firestore while new ones commit batches and
transactions to Flyerbase. Turn on
[atomic groups](../migrate/firebase-bridge/README.md#atomic-groups-on-the-way-back)
in the reverse bridge, so that they see all of a commit or none of it. It needs a
data service that lists a document's commits (`GET /v1/transactions?after=`).

**Deletes.** A document that is gone from Firestore no longer says when it was
deleted. The forward bridge brings that time to Flyerbase, and until it does,
the reverse bridge holds back changes to that document, so that a late update
can't restore deleted data ([blocked
changes](../migrate/firebase-bridge/README.md#blocked-changes)). Keep the forward
bridge running for as long as the reverse bridge is.

Also in this stage:

- **Storage.** Copy existing objects into the Flyerbase bucket (Storage
  Transfer Service, or `rclone` for other clouds), and
  [register them](storage.md#importing-a-prefix) with `flyerbase storage
  import` so each has its `object.v1.finalized` event. Then flip uploads with the seam,
  one prefix at a time ([below](#storage-and-the-way-back)). Download URLs with Firebase tokens that are stored in documents keep
  working only while the old bucket exists, so rewrite them with the bridge's
  [`rewriteCollection`](../migrate/firebase-bridge/README.md#download-urls)
  once the reverse bridge is off, before the bucket goes.
- **Remote Config.** `flyerbase config import` turns the template into a
  [flag set](config.md#importing-from-remote-config), and names the conditions
  that have no counterpart. Publish it and
  point the seam's flag reader at an OpenFeature provider. Leave the migration
  flags themselves on Remote Config until the last slice has moved: a system
  should not carry the switch that turns it off.

#### Storage and the way back

Objects are not merged, so a prefix has one owner at a time: clients upload to
Firebase or to Flyerbase, never to both. The bridge has no continuous mirror from Flyerbase to
Firebase for objects. It has a [return copy](../migrate/firebase-bridge/README.md#the-way-back)
that you run when you go back.

**To move a prefix:**

1. Deny writes to it in Firebase's Storage rules. That stops old builds too, so
   raise the minimum build first if they upload.
2. Wait until the Storage mirror has caught up, and take the **baseline**
   (`STORAGE_STEP=baseline`). It compares every byte. If the buckets differ, repair
   them and take it again.
3. Tell the mirror that it no longer `owns` the prefix, and flip uploads and reads.
   Keep `gs://` references in the documents that old builds read.

**To go back:**

1. Pause uploads and deletes of the prefix on Flyerbase, with a rule.
2. Run the **return** (`STORAGE_STEP=return`). Run it again after a failure. If it isn't
   ready, it says why, and readers stay on Flyerbase.
3. When it is ready, flip reads and uploads to Firebase, allow writes there again, and
   give the prefix back to the mirror. Copied objects don't come round again.

| Stage | Can you go back? |
|---|---|
| Firebase takes the uploads, Flyerbase mirrors them | Yes, at once: Firebase has everything. |
| Flyerbase takes the uploads | Yes, after a return copy that reports ready. Uploads wait while it runs. |
| Documents were rewritten to Flyerbase's URLs | Only after they are written back: old readers can't open those. The report counts them. |
| The Firebase bucket is deleted | No. |

### 7. Cut over identity

Until now Firebase Authentication has signed everyone in. Because of stage 2,
every active client already holds a Flyerbase refresh token for the same uid,
so moving the identity provider does not sign anyone out.

| Sign-in method | How it moves |
|---|---|
| Google, Apple, OIDC, SAML | Configure the same provider in Keycloak (for one SAML or OIDC provider per customer, [from a script](auth-api.md#a-provider-for-each-customer); each customer's administrator has a new URL to enter), and import with `-realm` (below), so the same person gets the same uid. Code and rules that read `sign_in_attributes` need [some more setup](auth-api.md#which-provider-somebody-came-through). |
| Email and password | People keep their passwords. Import with `-realm-passwords` (below), and give the Auth API your project's [hash parameters](auth-api.md#email-and-password). It checks the Firebase hash at the first sign-in, and from then on Keycloak has the password with its own algorithm. The client posts to `accounts:signInWithPassword` instead of calling `signInWithEmailAndPassword`, and to [`accounts:sendPasswordResetLink`](auth-api.md#a-forgotten-password) instead of `sendPasswordResetEmail`. |
| Email link | The Auth API [sends such links](auth-api.md#email-links) over your mail server or a hook of yours. The client calls `accounts:sendSignInLink` and `accounts:signInWithEmailLink` instead of `sendSignInLinkToEmail` and `signInWithEmailLink`, and a server `accounts:createSignInLink` instead of `generateSignInWithEmailLink`. The links have the same parameters, `mode` and `oobCode`. |
| Phone | The import brings the numbers, and the Auth API [sends the codes](auth-api.md#phone-numbers) through a hook of yours, which calls your provider of text messages. The client calls `accounts:sendPhoneCode` and `accounts:signInWithPhone` instead of `signInWithPhoneNumber` and `confirm`. There is no reCAPTCHA: the limits on countries, numbers and callers take its place. Linking a number to an account that exists, and a number as second factor, aren't there yet. |
| Anonymous | Nothing to import. The uid already exists on the Flyerbase side. |
| Custom tokens | The Auth API [mints a user's token](auth-api.md#tokens-that-a-server-mints) for a server that names the uid, with claims for that token only. Change the server code that calls `createCustomToken`. What it gets is the token itself, so the client sends it as it is, instead of calling `signInWithCustomToken`, and asks your server for the next one: there is no refresh token. Rules that check for the provider `custom` stay as they are. |
| Users that a server manages | [The Auth API's calls](auth-api.md#managing-users-from-a-server) take the place of `createUser`, `updateUser`, `deleteUser` and `listUsers`, and `accounts:lookup` that of `getUser` and `getUserByEmail`. On Node.js, the bridge kit's [`getAuth()`](../migrate/firebase-bridge/README.md#look-after-users-from-server-code) makes them under Firebase's names: change the import. Elsewhere change the server code. |
| Blocking functions | Become [blocking hooks](auth-api.md#blocking-hooks). The bridge kit [runs yours unchanged](../migrate/firebase-bridge/README.md#run-a-blocking-function). |

Whoever signs in through Keycloak without a session from before must still be
the user they were. In this order:

1. Set up the realm: the providers, with the client or app ids that Firebase
   used, email sending, and the [settings for passwords](auth-api.md#email-and-password).
   Keep them in a file and let [`flyerbase realm apply`](auth-api.md#a-realm-as-code) write
   them. If you have no Keycloak yet, [the chart](identity-provider.md) installs one and
   applies the file. Nobody signs in through it yet.
2. `firebase auth:export users.json --format=json --project acme-prod`. That file leaves out
   accounts at OIDC and SAML providers. If you have any, write it with
   [the bridge](../migrate/firebase-bridge/README.md#export-the-users) instead.
3. Import with the realm, first with `-dry-run`. The report names who has no
   way into the realm, such as people with only a phone number, who
   [sign in at the Auth API](auth-api.md#phone-numbers), and who used a provider
   that you gave no alias:

   ```sh
   flyerbase users import users.json -firebase-project acme-prod -project acme -env prod \
     -realm https://id.example.com/realms/acme -realm-provider google.com=google \
     -realm-users realm-users.json -realm-passwords
   ```

4. Load the users into the realm, with the ids that the import has just linked:
   `kcadm.sh create partialImport -r acme -f realm-users.json -o > loaded.json`,
   and check that it skipped nobody who isn't in the file
   ([how](auth-api.md#into-a-keycloak-realm)).
5. Add the realm to the Auth API's upstreams, without `preserveSubject`, and
   [`passwords`](auth-api.md#email-and-password) if people have some.
6. Sign in as one person of each kind on a new device, and compare the uid.
7. Ship the build that signs in through Keycloak. Until old builds are gone,
   people still sign up in Firebase: repeat steps 2 to 4 now and then, and once more
   after the last old build.

Import again as often as you like. Once you have blocked people or set roles in
Flyerbase, add `-keep-access`, which leaves
[their access](auth-api.md#importing-users) as it is. People you deleted in
Flyerbase stay deleted, also if the export still has them.

A password that somebody changes in Firebase after you loaded them into the realm
isn't carried over by the next import. Those people need a new one.

Keep Firebase as an upstream until old builds are below the floor, then remove
it.

#### Going back to Firebase Authentication

Accepting Firebase's tokens again isn't enough: whoever signed up since the cutover
isn't in Firebase, and blocks, roles and claims changed since aren't there either.
As long as the Firebase project exists, bring them back in this order:

1. Have Firebase as an upstream with `preserveSubject`, if you removed it, and keep the realm
   as one too. Sessions go on: they are Flyerbase's own.
2. `firebase auth:export now.json --format=json --project acme-prod`, by somebody who
   may read password hashes.
3. Write the file for Firebase, and read
   [what the command says](auth-api.md#exporting-users-for-firebase) about people left out:

   ```sh
   flyerbase users export back.json -firebase-project acme-prod -firebase-users now.json \
     -project acme -env prod -realm https://id.example.com/realms/acme \
     -realm-provider google.com=google -realm-client flyerbase-auth -realm-secret-file secret
   ```

4. Link the same file here. Without this, somebody who signed up since the cutover is
   refused when they come with a Firebase token, since their uid is taken:
   `flyerbase users import back.json -firebase-project acme-prod -project acme -env prod -keep-access`.
5. Load it into Firebase, with your project's
   [hash parameters](auth-api.md#email-and-password):

   ```sh
   firebase auth:import back.json --project acme-prod --hash-algo=SCRYPT \
     --hash-key=... --salt-separator=... --rounds=8 --mem-cost=14
   ```

6. Delete the people in Firebase whom the report names as deleted here.
7. Let the app sign in through Firebase again. Repeat steps 2 to 6 when nobody uses the
   build that signs in through Keycloak any more, and then remove the realm.

What happens to each way of signing in:

| Sign-in method | On the way back |
|---|---|
| Password, not changed since the cutover | Works in Firebase. The hash that Firebase still has is kept. |
| Password set or changed since the cutover | Doesn't come along: Keycloak's hash isn't one that this import carries. The old password doesn't work either. Send these people, whom the report names, a reset with `sendPasswordResetEmail`, or let them use an email link. |
| Google, Apple and other providers in the file | Works, with the same uid, if the realm uses the same client or app ids as Firebase. |
| OIDC and SAML | `auth:import` doesn't take them. The report names whose account is left out. Add it with `providerToLink` of the Admin SDK's `updateUser`. |
| Phone | Works with the same number. |
| Anonymous | People keep their Flyerbase session. |

[A test](../internal/auth/firebaseback_test.go) goes there and back with the export and
the checks of Firebase's own command line tool and with its Auth emulator: somebody who signed up after
the cutover and somebody whose claims and block were changed are in Firebase afterwards with
the same uid and state, and sign in, or don't. The emulator doesn't check password hashes, and nobody
has run this against a real Firebase project yet. So rehearse it with a second project
before the cutover.

### 8. Retire

1. Raise the minimum supported build to the first one with the seam, and wait
   for the old-build write rate in Firestore to reach zero.
2. Turn off the reverse bridge. Deploy Firebase rules that deny every write.
3. Run the parity job one last time. Turn off the forward bridge.
4. Take a final Firestore export and keep it with the [log archive](archive.md).
5. Delete the functions, then the data, then the project.

## Order of slices

Dependencies decide the order across products:

1. **Seam, edge, identity.** Everything else needs a principal.
2. **A new feature.** Build the next feature on Flyerbase only. It proves the
   path end to end with no migration risk.
3. **Read-mostly collections**, then collections with one writer.
4. **Event functions** of collections that are mirrored.
5. **Storage**, with the collections that reference it.
6. **Shared, write-heavy collections**, after the minimum build has been raised.
7. **Config**, then **identity provider**, then **retire**.

## Product by product

| Firebase | Moves to | How it moves | State |
|---|---|---|---|
| Authentication | Auth API, Keycloak | Federate (stage 2), then import (stage 7) | Runs today, with uid preservation and user import. |
| Firestore | Data API, event log, Postgres projections | Mirror, flip reads, flip writes, or keep the Firebase SDKs ([below](#keep-the-firebase-sdks)) | Runs today, the bridge included. |
| Firestore indexes | Composite indexes | The Data API reads `firestore.indexes.json` as is ([queries](data-api.md#queries)) | Runs today |
| Security Rules | Cedar rules, OpenFGA | Translate by hand, replay recorded requests, shadow, canary | Runs today |
| Cloud Functions, events | Function with a trigger | Dry run from mirrored events, then switch the live side | Runs today |
| Cloud Functions, HTTP and callable | [Public function](functions.md#public-functions) on Knative | A new address for its callers, or a [weighted route](#split-an-http-function) at the edge | Runs today, on a cluster with the edge installed |
| Scheduler, Cloud Tasks | Schedules, task queues | Disable one side, enable the other. The bridge kit has a [`getFunctions().taskQueue()`](../migrate/firebase-bridge/README.md#run-it-when-a-task-is-dispatched) for the code that adds tasks | Runs today |
| Pub/Sub | [Topics](functions.md#topics) | Subscribers first, then publishers ([below](#move-a-pubsub-topic)) | Runs today, without ordering keys and message schemas |
| Cloud Storage | Storage API on any S3 store | Copy, mirror, flip uploads | Runs today, including `flyerbase storage import`, the bridge's Storage triggers, download URL rewrite, and [`getStorage()` for server code](../migrate/firebase-bridge/README.md#read-and-write-files). |
| Remote Config | Config API, flagd, OpenFeature | Import the template as a flag set | Runs today |
| Hosting | Hosting server | Name the domain in the [environment's values](edge.md#your-own-domains), then point its DNS at the edge | Runs today, on a cluster with the edge installed |
| Cloud Messaging | [Messaging API](messaging.md) | Leave it, or move the token registry and the fan-out ([below](#push-messages)). Delivery passes through FCM and APNs either way | Runs today |
| App Check | The services [check Firebase's tokens](auth-api.md#app-check) | Keep it, and turn on `-firebase-app-check` | Runs today. An attestation service of Flyerbase's own is on the roadmap |
| Realtime Database | Open decision | Keep it, or model the tree as documents | Not planned yet |
| Analytics, Crashlytics, Performance | Out of scope | Keep them, or export with OpenTelemetry | Stays |

## Deploy from CI

`firebase deploy` in a pipeline becomes [`flyerbase deploy`](deploy.md). One file names the
rules, the index file, the functions and the sites. The command takes them to an environment,
waits until each is live, and ends with a report that the pipeline can read.

| In your Firebase project | In `flyerbase.yaml` |
|---|---|
| `firestore.rules` | `rules`: the directory that [`flyerbase rules import`](rules-firestore.md) writes |
| `firestore.indexes.json` | `indexes`: the same file |
| `functions/` | `functions`: the `Function` resources that [the kit makes of the codebase](../migrate/firebase-bridge/README.md#deploy-a-whole-codebase) |
| `hosting` in `firebase.json` | `sites`: the built directory, with the same `firebase.json` as `config` |
| A project of its own for staging | [An environment](projects.md#create), chosen with `-env` |

While both sides run, one pipeline can deploy to both: `firebase deploy` and
`flyerbase deploy`, one after the other, from the same commit.

## Split an HTTP function

An address of your own can lead to the Cloud Function and to the public Flyerbase
function `checkout` at once, by weight. A [rollout](rollouts.md) moves the weights, and
gives everything back to Cloud Functions when the function on Flyerbase fails too often.

1. Copy [`split.yaml`](../deploy/gateway/function-split/split.yaml) into the
   environment's namespace, and change the hosts and names. It needs the edge with
   [`enableBackend`](edge.md#install-the-edge). At first Cloud Functions gets everything.
   `https://api.example.com/checkout/orders` reaches either side as `/orders`, with the
   method, body and token of the caller.
2. Move the callers to that address, which changes nothing yet for them. An app with
   callable functions gives the SDK the address in place of a region:
   `getFunctions(app, 'https://api.example.com')`. Callers of the old
   `cloudfunctions.net` or `run.app` address stay with Cloud Functions, so installed
   apps move only with an update.
3. Set `rollouts.bindRoutes` in the env chart, so that the rollouts service may change
   the route.
4. Start the rollout in
   [`rollout.json`](../deploy/gateway/function-split/rollout.json) with
   `flyerbase rollout start -f rollout.json` ([rollouts](rollouts.md#api-and-cli)). It goes from 1 to 10 to 50 percent, waits there for your
   go-ahead, and then moves everything. If more than 1 percent of the answers from
   Flyerbase are server errors, it sets the weights back to 100 and 0.

To go back later, start a rollout with `stable` and `candidate` exchanged and the check on
`backend/0`, or set the weights by hand.

- Each request goes to one side by chance, so one caller can meet both. Both have to
  accept the same tokens and work on the same data ([stages](#the-stages)).
- The check sees status codes only. Add one on latency or on a number of your own if a
  wrong answer can come with a 200.
- The route has no request limits until you give its `BackendTrafficPolicy` some.
- What is tested is a real Envoy with stand-ins for both sides, not a deployed Cloud
  Function.

## Move a Pub/Sub topic

1. Give each `onMessagePublished` function a Function with `trigger.topic` and the topic's name. The bridge kit
   [does this for a whole codebase](../migrate/firebase-bridge/README.md#deploy-a-whole-codebase) and runs the function
   unchanged. If you write the handler anew: in Firebase and in Flyerbase, `event.data.message` has `json`, `attributes`, `messageId` and `publishTime`, so a handler that reads
   those stays as it is. Two differences: a payload that was published as JSON has no `data`, and `messageId` has
   another form.
2. Declare the topic in the rules and permit its publishers ([rules](rules.md#topics)).
3. Point the publishers at Flyerbase. On Node.js, change the import to the bridge kit's `PubSub`. It publishes with the
   function's own token, and needs `FLYERBASE_DATA_URL` and `FLYERBASE_AUTH_URL`:

   ```ts
   import { PubSub } from '@flyerbase/firebase-bridge/pubsub'; // was '@google-cloud/pubsub'

   await new PubSub().topic('user-signed-up').publishMessage({ json: { uid }, attributes: { plan: 'free' } });
   ```

   Errors have Pub/Sub's codes. An ordering key and a callback are errors. It only publishes: it makes no topics, which
   need no setup, and no subscriptions. Outside a function of Flyerbase, make a `new PubSub({ url, token })`.
   In another language, send [a request](functions.md#topics) with the same fields.

Publish to one side at a time, or each message is handled twice. Leave the Firebase functions in place until they have
no message left. Messages that Google's own products publish, such as budget alerts, go on arriving in Pub/Sub:
let a small function there pass them on.

## Push messages

Nothing on people's devices changes, so push messages can stay as they are. `getMessaging()` of `firebase-admin/messaging`
goes on sending to the same tokens and topics of the Firebase project, also from a function that runs on Flyerbase. It needs
a credential of that project, such as a service account's key in a [secret](functions.md#secrets).

Move them if you want the [Messaging API](messaging.md) to keep the devices: it sends to a person instead of a token, has the
rules decide who may send, and says which device got a message. It hands the messages to FCM with your project's credential.
The app then registers its token with `POST /v1/messaging/devices` and subscribes to topics there, and the server sends
with `POST /v1/messaging/messages`. Firebase has no list of a topic's devices, so each device subscribes again
when the new version of the app first runs. While the old version is still around, send over Flyerbase to people with a
registered device and over Firebase to the others, so that nobody gets a message twice.

## Move functions of users

A function that runs when somebody signs up or is deleted (`auth.user().onCreate`, `onDelete`) gets a Function with
[`trigger.user`](functions.md#users). The bridge kit
[runs and deploys it unchanged](../migrate/firebase-bridge/README.md#functions-of-users).

Move it together with sign-in, not before. As long as people sign in to Firebase Authentication, sign-ups and deletions happen
there, and Firebase goes on running its functions. Flyerbase doesn't take those people for new, neither when you
import them nor when they first come with their Firebase token, so nobody is welcomed twice. Once your app signs in
through Flyerbase, whoever signs up is new here, and only here.

## Keep the Firebase SDKs

The seam is the general path. For Firestore data there is a shorter one: the
[Firestore-compatible endpoint](firestore-api.md) serves the Firestore API in
front of the Data API, so an app on the Firebase SDKs keeps its code and
changes only the SDK's host setting. Stages 5 and 6 then flip by build or by
config instead of by flag: an old build talks to Firestore, a new one with the
other host talks to Flyerbase, and the bridge keeps both sides current in
between. Rules still have to be translated to Cedar
([`flyerbase rules import`](rules-firestore.md)). Sign-in can stay on Firebase
for a while, because the Data API also verifies Firebase ID tokens
([credentials](firestore-api.md#credentials)).

Check what your app uses against the endpoint's
[compatibility table](firestore-api.md#compatibility) first. The Firebase JS
SDK's own integration tests run against it every week. All of
the lite SDK's tests pass, and 99% of the full SDK's, in Node and in a browser. The
section names what the others need, and an app that avoids that works unchanged.

## What you can do after that you could not do before

The migration is also the first use of what Firebase lacks
([spec section 4](architecture/spec.md#4-what-firebase-does-not-do)):

- the bridge's dead letters can be inspected and redriven;
- any slice can be rebuilt from the log into a new projection and compared
  before it serves reads ([projections](projections.md));
- every rule change after the migration ships as shadow, canary and rollback.

## What still has to be built

The bridge kit is complete, and the realm for stage 7 comes [from a file](auth-api.md#a-realm-as-code).
Signing up with a password isn't in the Auth API. A server can
[create the user](auth-api.md#managing-users-from-a-server), or people sign up with an
[email link](auth-api.md#email-links).

## Rehearse it locally

Run the Firebase Local Emulator Suite next to the Flyerbase
[local cluster](dev.md). Point the bridge at both, replay a production export
into the Firestore emulator, and walk through every stage, including each
rollback, before touching production.
