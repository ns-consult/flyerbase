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

The erased event stays as the subject's last message, so versions and
`ifVersion` checks keep working and the path can be created again. `Erase`
is idempotent: run it again after any failure. A document that is missing
or already erased is scrubbed of anything left before its erased event.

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

Not built yet: secure-deleting `requested` and `planned` after
`completeBy`, `erase user` (with the personal data map, #292), `erase
reapply -since` for restores, and the chart value that turns the worker on.
After those come identity (#293) and the archive rewrite (#294).
