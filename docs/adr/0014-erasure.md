# ADR-0014: Erase personal data with a ledgered job and a 30 day window

| | |
|---|---|
| Status | Accepted |
| Date | 2026-12-22 |
| Deciders | Nick (30 day window, 2026-12-22), project thread (draft) |
| Issue | #277 |

## Context

Flyerbase is log-first ([ADR-0002](0002-log-first-persistence.md)): every
version of every document stays in the commit log, and the archiver copies
the log to Parquet segments and an Iceberg table
([archive](../archive.md)). Nothing can make personal data go away:

- **The delete event keeps the data.** `document.v1.deleted` carries `old`,
  the document's last fields, and its schema requires it. The compactor
  planned in #275 keeps each subject's last event, so after a delete the
  last fields would stay in the hot stream for good.
- **JetStream purge is not erasure.** `PurgeEx` in nats-server v2.15.4 marks
  messages deleted in the block's delete map; their bytes stay in the block
  file until the whole block is removed. Only `EraseMsg` (the client's
  `SecureDeleteMsg`) overwrites a message.
- **The archive has no rewrite path.** Segments are written once, and the
  Iceberg table references them by path. Iceberg manifests also keep
  per-column lower and upper bounds, so old manifests can hold fragments of
  `path`, `auth_id` and `event` after the data file is gone.
- **Copies live elsewhere.** The identity stream `FB_{P}_{E}_AUTH` (email,
  provider subject in `auth.link.{issuer}.{sub}`), Keycloak's own database,
  user files in the versioned storage bucket (noncurrent versions kept 30
  days, plus Cloud Storage's default 7 day soft delete), relationship tuples
  and OpenFGA's changelog, messaging tokens, embeddings in pgvector, agent
  transcripts in `FB_{P}_{E}_AGENTS`, the dead letter stream (14 days),
  decision log events, and traces.
- **Backups.** The `flyerbase-env` chart's CloudNativePG `Cluster` has no
  backup section today, and JetStream volumes have no snapshots. Whoever
  adds either needs a stated retention, or erasure never finishes.
- **Batches assume all their events exist.** The materializer waits for
  `transactionsize` events of a batch (`txRemaining`). Deleting one event of
  an old batch would make a rebuild wait forever. The #275 compactor has
  the same problem.

`sensitivity` and `purpose` ([contracts](../contracts.md)) say where an
event may be delivered, not how to remove it.

## Decision

**An erasure job removes a data subject's personal data from every store it
can find, records the request in a ledger, and is complete when the last
copy it cannot rewrite (a backup, a soft-deleted object) ages out. That
window, W, is 30 days, and every store that the job cannot rewrite must
expire data within W.**

### 1. Requests and the ledger

- A new stream per environment, `FB_{P}_{E}_ERASURE`, subject
  `fb.{p}.{e}.erasure.{request}`. It has no `MaxAge` and is never compacted.
- `flyerbase erase user <uid>` and `flyerbase erase paths <path>...`
  (operator tokens), and later a self-service `DELETE /v1/users/me` on the
  Auth API, append `erasure.v1.requested` with the request id, who asked,
  and the scope (a uid, or document paths).
- The job resolves the scope into a frozen plan (section 2) and appends it
  as `erasure.v1.planned`: the document paths, object names, relationship
  tuples and session ids it will erase.
- When every step is done it appends `erasure.v1.completed` with counts per
  store, the residuals it could not reach, and `completeBy` (now + W). It
  carries no personal data.
- After `completeBy`, the job secure-deletes the request's `requested` and
  `planned` events, so the ledger keeps only the `completed` record. Until
  then the ledger is how a restore re-applies erasure (section 5).

The job runs as `flyerbase-data -erasure`, one replica, reading the ledger.
It is idempotent: every step can run again, so a crash resumes from the
last event of the request.

### 2. Finding the data (the data map)

The governance config (`data.governance.{collection}`) gains a `personal`
entry that says whose data a collection holds:

```yaml
data:
  governance:
    users:    { sensitivity: confidential, personal: { subject: id } }        # users/{uid} and its subcollections
    comments: { sensitivity: internal,     personal: { subject: field:authorId } }
    flyers:   { sensitivity: internal,     personal: { subject: field:ownerId, objects: "uploads/flyers/{id}" } }
```

For a uid, the plan holds:

- **Documents** whose subject matches (a projection query per mapped
  collection), and every document under their paths.
- **Objects** named by the mapped `objects` patterns, plus `users/{uid}/`
  prefixes in each bucket.
- **Identity:** the user subject, its link subjects, the Keycloak user.
- **Relationships** whose user is `user:{uid}`, and messaging tokens with
  that uid.
- **Agent sessions** with `onbehalfof = uid`.

The plan lists the collections that have documents but no governance entry
as `unmapped`, and `flyerbase erase` prints them. Free text that mentions a
person (a name in someone else's comment) is not found by the map; the
ADR does not claim to find it. An app owner fixes that by mapping the
collection or by retention.

Events that other people's actions caused keep `authid`, `onbehalfof` and
`decision.v1.made` subjects as the uid. Once the identity subject is erased
the uid is a random string with no link to a person, and keeping it keeps
the audit chain intact. Apps must not use emails or names as document ids
or uids; the docs will say so.

### 3. Erasing from the commit log

For each document in the plan, per shard stream
([ADR-0013](0013-commit-log-sharding.md)):

1. Append `document.v1.erased` through the Data API, with `ifVersion` the
   current version. Its data is empty: no `old`. Consumers treat it as a
   delete: `Log.Current` returns not found, the projection writes the
   deleted row (data `NULL`), realtime removes the document from listeners,
   the vectors indexer drops the embedding, and triggers that listen for
   deletes get it as its own type, so functions that keep derived data can
   remove it.
2. Wait until the projection, the vectors indexer and the archiver have
   passed that sequence.
3. List the subject's earlier sequences (an ordered consumer filtered to
   the subject) and `SecureDeleteMsg` each one. The `erased` event stays as
   the subject's last message, so `ExpectLastSequencePerSubject` and
   versions keep working, and the path can be created again.

Identity: append `auth.v1.userDeleted` with only `uid` and `deletedAt`
(the schema events.md says is missing), secure-delete the user subject's
earlier events, and secure-delete every message on its link subjects, so
the same Google account can sign up again as a new user. Then delete the
Keycloak user through the admin API. Relationship tuples are deleted
through the relationships API, which writes `relationship.v1.deleted`;
earlier tuple events are secure-deleted the same way. Messaging tokens are
unregistered.

**Batch readers change.** A batch ends at its `transactionsize` or at the
first event with another `transactionid`, whichever comes first. Erasure
only removes events older than an `erased` event on the same subject, so a
reader of history always finds a later event, and nothing waits on a batch
member that is gone. This applies to the materializer, archive replay,
`flyerbase replay` and realtime catch-up. The #275 work makes this change
in the materializer, and its compactor keeps an `erased` event as a
subject's last event, as it keeps a delete.

Agent sessions in the plan are secure-deleted by subject. Streams the plan
cannot search get a `MaxAge` no longer than W: `AGENTS` (none today),
`DLQ` (14 days today), `SCHEDULES` and `MESSAGING` (7 days), `TASKS` (work
queue). A chart value lowers it further. `AGENTS` also holds model usage,
so budget windows must fit inside W or usage rolls up somewhere else first.

### 4. Erasing from the archive and Iceberg

For each archived segment that holds an erased sequence:

1. Read it, drop those rows, and write the result as a new revision,
   `{first}-{last}.r{n}.parquet`. `parseKey` learns the optional revision,
   and `Segments` keeps only the highest revision of a range, so replay
   and the high water mark do not change.
2. With Iceberg on, commit `ReplaceDataFilesByPath(old, new)` (iceberg-go
   v0.8.0), then `ExpireSnapshots` for every snapshot older than that
   commit, with post-commit cleanup on, so the old data file, manifests and
   manifest lists are deleted. The table sets
   `write.metadata.delete-after-commit.enabled=true` and a small
   `write.metadata.previous-versions-max`, so old metadata files go too.
   Analytics loses time travel to before an erasure; that is the point.
3. Delete the old segment object, with or without Iceberg.

Segments older than 90 days are in Coldline, so a rewrite pays a retrieval
fee; they have passed Coldline's 90 day minimum, so deleting them should not. Cloud Storage keeps deleted
objects for its 7 day soft delete; that counts inside W.

### 5. Postgres, objects and backups

- **Projection:** the row keeps only path, seq and `deleted`. The job runs
  a plain `VACUUM` on the generations it touched, so dead tuples with the
  old JSON are reclaimed. WAL that already left the server is covered by
  backup retention below.
- **Objects:** delete the live object and every noncurrent generation
  (the bucket is versioned), which leaves only the 7 day soft delete.
- **Backups (the retention window):** when Postgres backups are added
  (Barman Cloud to Cloud Storage), base backups and WAL are kept 21 days
  (`retentionPolicy: "21d"`), which with the 7 day soft delete stays within
  W. The same rule applies to JetStream volume snapshots, Keycloak's
  database and the OpenTofu-managed buckets if anyone backs them up. The
  chart refuses a backup retention above W minus 7 days unless
  `erasure.window` is raised with it.
- **Restore:** after restoring Postgres, a JetStream volume or Keycloak
  from a backup, the operator runs `flyerbase erase reapply -since
  <backup time>`, which runs every ledger request newer than the backup
  again. The runbook makes this a required restore step.

### 6. Crypto-shredding, later

Not built now. When needed, the `personal` map gains `fields`, and the Data
API encrypts those fields in event data with a per-subject data key
(AES-256-GCM), wrapped by a key encryption key in Cloud KMS or OpenBao. The
projection keeps plaintext, because it can be erased directly. Erasing a
subject destroys its key, which covers copies the job cannot find or
rewrite: old backups, exported archives, a replica someone copied. It does
not cover paths, uids or unmapped fields, so the job above stays.

## Alternatives considered

- **Crypto-shredding first.** Covers backups without a window, but needs
  key management on every write, read, trigger and replay first, leaves
  paths and unmapped data, and blocks erasure on a large build. Kept as
  section 6.
- **Rewrite the stream** (copy it without the erased events and cut over).
  Changes every sequence, and sequences are document versions. Far more
  work than deleting messages in place.
- **JetStream purge with keep 1.** Logical delete only; the bytes stay on
  disk until the block goes, and the last event kept is the `deleted` one
  with `old`.
- **Iceberg delete files (merge-on-read).** Hides rows without removing
  them; the old data file stays until a rewrite, which is the step we do
  anyway.
- **Retention alone** (bound every store by age). Breaks the commit log,
  where the latest event of a document must stay (#275), and a person's
  data in a live document never expires.
- **Rewrite `authid` in other people's events to an erasure token.** Events
  are immutable in JetStream, so this means deleting and re-appending, which
  breaks versions and the audit chain. The uid is unlinkable once identity
  is erased.

## Consequences

- An app can honour a deletion request in one command, and later from the
  client, like Firebase's Delete User Data extension but covering the log,
  the archive and backups.
- New event types: `document.v1.erased`, `erasure.v1.requested`,
  `.planned`, `.completed`, and a schema for `auth.v1.userDeleted`. Every
  delete consumer handles `erased`.
- Every stream other than the commit log, identity, relationships and the
  ledger gets a `MaxAge` within W, which changes the agent transcript
  default from forever to 30 days.
- Erasure is slow and expensive by design: per-message deletes, segment
  rewrites, Coldline reads. Requests are rare, so this is acceptable;
  `flyerbase.erasure.*` metrics show how long each took.
- Iceberg loses snapshots older than the last erasure.
- Batch readers change; #275 makes the materializer change.

Follow-ups: the ledger and `flyerbase erase` (#291), the governance
`personal` map (#292), identity erasure and the self-service endpoint
(#293), archive rewrite and Iceberg expiry (#294), `MaxAge` defaults (#295),
Postgres backups with the 21 day retention and the restore runbook (#296).
The batch reader change is part of #275. The spike (#297) confirmed that
`SecureDeleteMsg` overwrites on every replica of an R3 stream; each
replica's Raft log kept the original for 2m56s, until a stream snapshot
compacted it ([erasure](../erasure.md#replicated-streams)).

## Reopen condition

- A replicated stream keeps erased messages on disk past W, for example
  if a nats-server upgrade stops snapshotting idle streams.
- An app needs backups or archives kept longer than W, or a customer asks
  for erasure proof that covers copies outside our stores. Either moves
  crypto-shredding (section 6) forward.
- An erasure takes longer than a day for a user with fewer than 10,000
  documents, measured by `flyerbase.erasure.duration`.
