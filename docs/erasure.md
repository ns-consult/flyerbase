# Erasure

Flyerbase keeps every version of every document in the commit log, so
deleting a document is not enough to remove a person's data.
[ADR-0014](adr/0014-erasure.md) describes how erasure removes it from every
store within 30 days. This page tracks what is built.

## Erasing a document from the commit log

`internal/erasure.Eraser.Erase(ctx, path)` does section 3 of the ADR for one
document:

1. It appends `document.v1.erased` through the Data API as the system
   principal `flyerbase-erasure`. The event has no data, and every consumer
   treats it as a delete ([events](events.md#event-types)).
2. It waits until every durable consumer of the document's stream (the
   projection, vector indexes, function and agent triggers) has
   acknowledged the erased event, and until the log archive holds it when
   one is configured. If a reader stays behind past `Timeout`, it fails with
   `ErrReadersBehind` and nothing is removed yet.
3. It calls `SecureDeleteMsg` on every earlier event of the document's
   subject, which overwrites the message instead of only marking it
   deleted. On a sharded database it works on the document's shard stream.

### The log archive

The archive keeps a copy of every event in Parquet segments. Once the
erased documents are scrubbed from the log, the worker reads each
segment up to the latest erased event, and writes every segment that holds
an earlier event of an erased document again without it, as the next
revision (`{first}-{last}.r{n}.parquet`). With Iceberg on, the table swaps
the data file and expires every earlier snapshot, so time travel can't
read the erased rows, and iceberg-go deletes the old file and manifests.
Then the old segment is deleted. `completed.archived` counts the archived
events removed. A crash between the two writes is finished on the next
run.

The archive and storage buckets are not versioned. If you turn on
versioning for either, add a lifecycle rule that deletes noncurrent
versions within 7 days, or old versions keep the erased bytes past the
window.

A [data warehouse](warehouse.md#erased-documents) that loads from the archive has copies of
its own. The load script deletes an erased document's changes there at its next run.

Then the worker deletes the documents from every
[copy of an earlier time](projections.md#a-copy-of-an-earlier-time), since copies don't follow
the log. While one is being built, which can have read a document before it was erased, the
request waits and is tried again a minute later.

When the worker has erased documents it also runs a plain `VACUUM` on
every projection generation table (`docs_g{n}`), so the old row versions
that still held the erased data are freed for reuse. It takes no exclusive
lock.

The erased event stays as the subject's last message, so versions and
`ifVersion` checks keep working and the path can be created again. `Erase`
is idempotent: run it again after any failure. A document that is missing
or already erased is scrubbed of anything left before its erased event.

### Replicated streams

On an R3 stream `SecureDeleteMsg` goes through the stream's Raft group, and
every replica overwrites the message in its own message blocks. Each
replica's Raft log (`jetstream/$SYS/_js_/S-R3F-*/msgs`) still holds the
original until the next stream snapshot compacts it. With nats-server 2.15
that snapshot is taken every 2 to 3 minutes, and the spike in #297 saw the
bytes gone from every replica 2m56s after the delete, well inside the 30
day window. `TestSecureDeleteOnR3` in `internal/erasure` checks this on a
three-server cluster in-process; set `FLYERBASE_SPIKE_RAFT=1` to have it
wait for the snapshot too.

## Requests and the ledger

Each project environment has a ledger, the stream `FB_{P}_{E}_ERASURE`, with
one subject per request (`fb.{p}.{e}.erasure.{request}`). It has no `MaxAge`
and is never compacted.

```sh
flyerbase erase paths -project acme -env prod -by ops@example.com users/u1 comments/c9
flyerbase erase status <request>
```

`erase paths` appends `erasure.v1.requested` and prints the request id;
`-wait 10m` waits for it to complete. The worker, `flyerbase-data -erasure`
(one replica, beside `-materialize`), takes each request through:

1. `erasure.v1.planned`: the frozen list of documents (the paths, cleaned,
   sorted, without repeats).
2. `Eraser.Erase` for each document. If one fails, for example because a
   reader is behind, the request stays planned and is tried again a
   minute later.
3. `erasure.v1.completed`: how many documents and earlier events were
   erased, the stores not covered yet (`residuals`), and `completeBy`, 30
   days on. It names no document or person.

Each step appends only if the request's last event is the one it read, so
two workers never both move a request on, and a crash resumes from the
last event.

Turn the worker on in the Helm chart with `archive.erasure.enabled: true`;
it runs in the `flyerbase-archiver` pod.

### Streams that age out

Streams the job does not scrub keep events for less than the window, so
copies it missed still go:

| Stream | Kept for | Notes |
|---|---|---|
| `AGENTS` (sessions, model usage) | 30 days | Sessions on a user's behalf are also erased. Swarm budgets count in a key-value store, so they don't depend on it. |
| `DLQ` | 14 days | Counted from the first failure. [Sending an event again](functions.md#dead-letters) makes no copy of it, and `flyerbase functions forget` overwrites it at once. |
| `AUTHLINKS` ([email links](auth-api.md#email-links)) | A day after the link's end | Has the address, until the link is used. |
| `AUTHCODES` ([phone numbers](auth-api.md#phone-numbers)) | 10 minutes after the code's end | Has the number, until the code is used. |
| `MESSAGES` (sends, receipts) | 7 days | |
| `JOBS` (ends of [jobs' runs](jobs.md)) | 7 days | |
| `RUNS` (the runs, with the data they were started with) | 30 days after a run's last change | A key-value bucket. The cluster keeps a run and its logs for a day after its end. |
| `TOPICS` (messages published to [topics](functions.md#topics)) | 7 days | |

The commit log, `AUTH`, `STORAGE` and the messaging registry are scrubbed
by the job instead. The erasure ledger keeps only `completed` records
after the window.

### After completeBy

Every hour the worker sweeps the ledger. For each completed request whose
`completeBy` has passed, it secure-deletes the `requested` and `planned`
events, which name documents and who asked. Only the `completed` record
stays, so the ledger holds no personal data past the 30 days, and
`erase status` still answers with `completed`.

### The copies of accounts and other streams

The archiver copies accounts, sessions, devices and the other streams to the
archive bucket ([what is copied](archive.md#everything-else-in-nats)). It
doesn't edit those copies. The next one, minutes after the erasure, is
without the erased data, and the older ones are deleted after
`archive.state.keep`, 7 days. Keep that well under 30 days.

### After restoring a backup

A backup taken before an erasure brings the erased data back. After
restoring Postgres, a JetStream volume, Keycloak or an
[export of the users](auth-api.md#exporting-users-and-restoring-them) from time T, ask again for every request made since then:

```sh
flyerbase erase reapply -project acme -env prod -by ops@example.com 2026-12-01T00:00:00Z
```

It prints one new request id per request it found, each with the same
documents. Requests older than 30 days have no details left, so keep
backups for less than that.

### Postgres backups

`postgres.backup.enabled` backs the projection database up to a bucket with
the [Barman Cloud plugin](https://cloudnative-pg.io/plugin-barman-cloud/):
WAL continuously, a base backup at once and then every day (`schedule`). On
GKE Argo CD installs the plugin next to the operator
(`deploy/argocd/barman-cloud.yaml`); elsewhere install the
`plugin-barman-cloud` chart in the operator's namespace first. It needs
cert-manager. Turning backups on restarts the database once.

```yaml
postgres:
  backup:
    enabled: true
    destinationPath: gs://acme-backups/prod
```

On GKE, grant the Kubernetes service account `{release}-pg` object access on
the bucket; elsewhere set `credentialsSecret` to a Secret with a service
account key under `credentials.json`. For Amazon S3, or a store that speaks
its protocol:

```yaml
postgres:
  backup:
    enabled: true
    destinationPath: s3://acme-backups/prod
    s3:
      endpoint: https://s3.example.com   # empty for Amazon
      region: eu-west-1
    # With S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY. Empty uses the IAM role
    # of the service account {release}-pg.
    credentialsSecret: acme-backup-keys
```

The runbook for a restore is in
[operations](operations.md#restore-postgres-from-a-backup), and CI runs it.
[Alerts](observability.md#alerts) fire when a backup fails or is late.

**Retention.** Backups and their WAL are kept for `retentionDays` (21). Cloud
Storage keeps deleted objects for `softDeleteDays` (7, the bucket default)
more, so a backup is gone 28 days after it was taken, inside the 30 day
window. For S3 set `softDeleteDays` to how long the bucket keeps old versions
of an object, 0 without versioning.

The chart refuses a longer retention unless `allowPastErasureWindow` is set.
What that means: a person who was erased is still in the older backups until
those end, so "deleted within 30 days" is no longer true, and whoever restores
one brings the person back until `flyerbase erase reapply` has run. That
command knows the details of requests for 30 days only. For an older backup
you need your own list of who was erased since. If you must keep backups
longer, say so in your privacy notice, and keep them where few can read them.

**A record of backup runs**, for an audit. Each run is a `Backup` object with
its start, end and result:

```sh
kubectl -n fb-acme-prod get backups.postgresql.cnpg.io -o json |
  jq -c '.items[] | {name: .metadata.name, phase: .status.phase, startedAt: .status.startedAt, stoppedAt: .status.stoppedAt, error: .status.error}'
```

These objects are no archive: they can go when their backup ends, and do go with the
environment. Run the command every day and keep its output outside the
cluster, best in a bucket with a retention lock. It names no person, so the
erasure window doesn't apply to it. Prometheus has the same as
`barman_cloud_cloudnative_pg_io_last_available_backup_timestamp`, for as long
as it keeps its data. As evidence of a restore keep the log of the `upgrade`
job, or better, of the runbook run once a year on a copy of your own
environment: it prints how long the restore took.

## Erasing a user: the personal data map

`data.governance` (the `-governance` flag of `flyerbase-data`) says, per
top-level collection, whose personal data it holds:

```yaml
data:
  governance:
    users:    { sensitivity: confidential, personal: { subject: id } }
    comments: { sensitivity: internal, personal: { subject: "field:authorId" } }
    flyers:   { personal: { subject: "field:owner.uid", objects: "uploads/flyers/{id}" } }
    venues:   { personal: { subject: none } }
```

- `subject: id`: the document id is the uid (`users/{uid}`).
- `subject: field:<name>`: a field, dotted for nested maps, holds the uid.
- `subject: none`: checked, holds no personal data.
- `objects`: the object of each matching document, as `{bucket}/{name}`
  with `{id}` and `{uid}` (`uploads/flyers/{id}` is object `flyers/{id}` in
  bucket `uploads`).

```sh
flyerbase erase user -project acme -env prod -by ops@example.com u1
```

The worker plans a user request from the projection. The plan includes
every live document that matches, everything under those documents
(subcollections share their top-level collection's entry), and the object
keys. It also lists the top-level collections that have documents but no
`personal` entry as `unmapped`. The map can't say whether those hold the
user's data. `completed` lists them by collection name, with a count of
objects not yet erased, as residuals.

The map finds a person by uid only. A name or email written inside someone
else's document is not found. So never use emails or names as uids or
document ids. Map each collection that holds personal data, or set a
retention for it.

For a user request the worker also secure-deletes the user's device
tokens from the messaging registry: each token still registered to them,
its topic memberships, and every link from the user to a token (old
unregistered ones too, since they name the uid). A token that moved to
another user stays with that user. `completed.messaging` counts the
messages removed. Sends and receipts age out of the messages stream after
7 days, well inside the window.

It also secure-deletes every agent session that ran on the user's behalf:
each session on the agents stream with an event whose `onbehalfof` is the
uid loses all its events. Sessions of self-mode agents and the model
gateway's usage events (token counts) stay. `completed.agentSessions`
counts the sessions. A session still running for the user when the
worker scans can add events afterwards; `erase reapply` erases those.

### Objects

With `-erasure-storage-bucket` (the chart sets it to `storage.bucket` when
storage is on), the worker also erases objects: those the `objects`
patterns name, and for a user everything in their owner folders
(`users/{uid}/...`, or the storage service's `-owner-folders`) in every
bucket that has storage events. For each it deletes the bytes, appends
`object.v1.deleted`, and once every durable reader of the storage stream
has passed that event, secure-deletes the object's earlier events (who
uploaded what). It reaches the bucket with the archive's S3 endpoint and
credentials, which the chart's defaults share with storage.
`completed.objects` counts the objects deleted.

### Identity

For a user request the worker also erases the identity the Auth API keeps
in its `AUTH` stream. It appends `auth.v1.userDeleted`, which holds only
the uid and `deletedAt`. Once every durable reader has passed it, also each
[function of users](functions.md#users), the
worker secure-deletes the user's earlier identity events (email, name,
providers, claims), the link from each of their upstream accounts, and the
record of [where their agents are signed in](auth-api.md#where-your-agents-are-signed-in),
which has their machines' names. The
user can no longer sign in or refresh a token, and live sessions drop it
within seconds. The same Google account can sign up again, as a new
user. `completed.identity` counts the events removed.

With `archive.erasure.keycloak.issuer` set, the worker first deletes the
user from that Keycloak realm through the admin API
(`DELETE /admin/realms/{realm}/users/{id}`), for each of the user's links
whose issuer is the realm. It signs in with client credentials as
`clientID` (default `flyerbase-erasure`), whose secret comes from the
Secret named by `clientSecret` (key `client-secret`). Create that client
in the realm as confidential, with a service account and only the
`realm-management` role `manage-users`, and with the client scope
`kc-admin-api`: since version 26.8.2 Keycloak refuses other clients' tokens
with 401. If Keycloak fails, the links are
left in place and the next attempt tries again. `completed.upstreamUsers`
counts the users deleted. Without an issuer, `completed` lists the
Keycloak user as a residual.

### Self-service deletion

With `auth.selfErasure` (Auth API flag `-self-erasure`), a signed-in user
can ask to erase their own account:

```sh
curl -X DELETE -H "Authorization: Bearer $TOKEN" https://auth.example.com/v1/users/me
```

The Auth API records a user request in the ledger, made by
`user:{uid}`, and answers 202 with its id; the worker then carries it out
like `flyerbase erase user`. Only the user's own token counts: workload
tokens and agents acting for the user get 403, and so does a disabled user.
The request can't be withdrawn, so the app should ask the user to confirm
first.

Like Firebase's `requires-recent-login`, the user must have signed in in
the last five minutes (Auth API flag `-recent-sign-in`). ID tokens carry
`auth_time`, the time of the sign-in, and a refresh keeps it, so a token
from a refresh doesn't count as a new sign-in. A stale sign-in gets 401
`{"error": "login_required"}`: have the user sign in again, then repeat
the request. A stolen token, ID or refresh, then can't erase an account
on its own.

Relationship tuples are written only by tests today; they get an erasure
step when a service writes them.
