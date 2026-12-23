# ADR-0021: Realtime Database: migrate to documents first, wire protocol only on demand

| | |
|---|---|
| Status | Proposed |
| Date | 2026-12-23 |
| Deciders | Backlog routine (design only; an owner accepts or picks another option) |
| Issue | #477 |

## Context

Firebase has two databases. Flyerbase covers Firestore: the Data API, the
realtime gateway and, for unchanged Firebase SDKs, the Firestore-compatible
endpoint (epic #327). The other database, the Realtime Database (RTDB), is
"an open decision" in the [spec](../architecture/spec.md) (component map:
"Realtime gateway over a tree-shaped database kind … Scope is an open
decision") and in the [migration guide](../migrating-from-firebase.md)
("Keep it, or model the tree as documents. Not planned yet"). Phase 4 (#25)
lists it as decision 10.

What an RTDB app depends on:

- **One JSON tree.** Reads, writes and listeners take any path. A write at
  `/rooms/r1/messages/-Nx…` and a listener on `/rooms/r1` are both normal.
  There are no documents and no size unit below the whole database.
- **Writes:** `set`, `update` (multi-path, atomic), `push` (time-ordered keys),
  `remove`, and transactions on one node (compare and set, retried on the
  client).
- **Listeners** on a path or a simple query (`orderByChild`, `orderByKey`,
  `orderByValue`, `startAt`/`endAt`/`equalTo`, `limitToFirst`/`Last`): value
  and child added, changed, removed and moved events.
- **Presence:** `.info/connected`, `onDisconnect().set/update/remove`, and
  `ServerValue.TIMESTAMP` and `increment`.
- **Rules:** a JSON tree of `.read`, `.write`, `.validate` and `.indexOn`
  expressions over `auth`, `data`, `newData` and `root`. Reads cascade: a
  `.read` that allows a path allows everything under it.
- **Transport:** the SDKs speak an undocumented JSON protocol over WebSocket,
  with long polling as a fallback. Its client code is open source in the
  Firebase SDKs (the `database` packages' `PersistentConnection`). There is
  also a documented REST API: `GET`/`PUT`/`PATCH`/`POST`/`DELETE` on
  `/path.json`, with streaming over Server-Sent Events.

What Flyerbase has to build on:

- The realtime gateway already streams document and query changes over SSE
  and WebSocket, resumes from log positions, and re-checks rules on every
  change ([realtime](../realtime.md)).
- The Data API's documents are maps with nested fields, updated with field
  masks and batches, and capped at 1 MiB per document.
- The Firestore endpoint shows that serving an undocumented Google SDK
  protocol in front of the Data API is tractable. It also shows the cost:
  the epic took a spike, 11 issues and its own hourly routine.
- The rules importer ([rules-firestore](../rules-firestore.md)) translates
  Firestore rules into Cedar and reports what it can't.

## Decision

**Recommended: A now, with presence. C only when a migrating app needs it.**

- **A: no RTDB API.** Add an RTDB chapter to the migration guide that maps the
  tree onto documents. Then add two realtime features that RTDB apps lean on
  and that Firestore apps want too:
  - **Presence:** the realtime gateway already sees connections open and
    close. A `presence` option on a WebSocket connection writes a document,
    such as `status/{uid}`, when the connection opens and another when the
    last one for that user closes. That covers `onDisconnect`'s main use.
  - **Server values** already exist for documents (`serverTimestamp`,
    `increment`).

  The tree-to-documents mapping in the guide: each child of a chosen
  root, such as `/rooms/{id}`, becomes a document. Nested objects become map
  fields, and big lists (`/rooms/{id}/messages`) become subcollections with
  time-ordered ids. Multi-path `update` becomes a batch. A node transaction
  becomes `runTransaction`. RTDB `.read`/`.write` rules map onto Cedar
  permits on the document types.

Two other options were weighed; see Alternatives considered:

- **B: an RTDB-shaped API over documents.** The documented REST API and its
  SSE streaming, served by a new `flyerbase-rtdb` service. Paths map onto
  documents as in A, configured per root.
- **C: the RTDB wire protocol**, so the unchanged Firebase RTDB SDKs work, as
  the Firestore endpoint does for Firestore. This is B plus the WebSocket
  protocol, the query semantics (child events, ordering by child), and an
  RTDB rules importer.

Size, in the same units as the Firestore epic:

| Option | Work | New services | Who it serves |
|---|---|---|---|
| A | 1 guide chapter, presence on the gateway (2 to 3 PRs) | none | every app; RTDB apps rewrite their data layer |
| B | A, plus a REST and SSE service, path-to-document config, conformance tests (about 6 issues) | `flyerbase-rtdb` | servers, scripts and devices using RTDB REST |
| C | B, plus the WebSocket protocol, query and child events, transactions, an RTDB rules importer, SDK conformance (about 12 issues, like #327) | `flyerbase-rtdb` | unchanged RTDB apps |

## Alternatives considered

- **B alone:** the REST API is documented and small. But RTDB apps use the
  SDKs, not REST, so B helps few of them, and B is most of the cost of C's
  data model with little of its value. B is still worth doing as step one
  if C is chosen.
- **C now:** the most valuable option for an RTDB app, and the one in keeping
  with the Firestore endpoint. It is not recommended yet. Firebase steers new
  apps to Firestore ([choose a database](https://firebase.google.com/docs/firestore/rtdb-vs-firestore)),
  nobody has asked for RTDB, and C would be the largest
  single piece of work on the roadmap. One deep tree also fits documents
  less well than Firestore does. Deep writes and listeners on high parents
  become wide patches and wide listener scopes, which the 1 MiB document
  limit and rules filters make harder.
- **A tree-shaped database kind on NATS key-value**, as the spec's component
  map sketched: native paths, without documents. It was dropped because it
  would be a second storage engine, beside the commit log and projections,
  with its own rules, archive, erasure and sharing. Every guarantee in
  [consistency](../consistency.md) would have to be proved again for it.

## Consequences

- Migrating RTDB apps rewrite their data layer onto documents, or onto the
  Firebase SDK's Firestore API, which then runs unchanged against the
  Firestore endpoint. The guide makes that a known, mechanical step.
- Presence becomes a first-class realtime feature for every app.
- The migration guide's RTDB row changes from "Open decision" to "migrate to
  documents (ADR-0021)".
- Follow-ups, once this is accepted: the guide chapter, and the presence
  option on the realtime gateway's WebSocket connection, with tests.

## Reopen condition

A team that wants to move an RTDB app to Flyerbase without rewriting it.
That shows up as an issue, a migration question in the colleague review
thread, or RTDB usage found in an app being assessed. Then start C, with
B's REST surface as its first part, as a new epic like #327.
