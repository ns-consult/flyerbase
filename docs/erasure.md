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

Not built yet: the erasure ledger, `flyerbase erase`, and the
`flyerbase-data -erasure` worker (#291). After those come the personal data
map (#292), identity (#293) and the archive rewrite (#294).
