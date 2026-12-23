# Operations runbooks

What to do when something goes wrong in a running environment. Each runbook
says how you notice, what still works, and the steps, in order.

The model behind all of them: the commit log (a JetStream stream per
database) is the source of truth. Postgres holds projections of it, which
can be rebuilt from the log and the archive ([projections](projections.md),
[archive](archive.md)). So losing Postgres loses no acknowledged write, and
losing the log is the one failure to guard against with replicas.

## A full commit log

**How you notice.** `FlyerbaseJetStreamStorageHigh` (75% for 15 minutes),
then `FlyerbaseJetStreamStorageCritical` (90%)
([observability](observability.md#alerts)). Once storage is full, every write
gets `507 Insufficient Storage`:

```json
{"error": "the commit log is full, so nothing was written; writes work again once an operator frees storage"}
```

Nothing was written, so clients may retry the same write later. Reads,
queries and listeners keep working from the projection. Inside the
services, the error is `commitlog.ErrFull`, which JetStream sends as error
code 10023 or 10047. The commit log returns it on the first refusal instead
of retrying.

**Steps.**

1. Check what is using the space: `nats stream report` (or the
   `flyerbase_jetstream_storage_used_bytes` gauge per stream).
2. If commit log compaction is off, turn it on: `archive.enabled` and
   `archive.compaction.enabled` in the environment's values
   ([archive](archive.md#compaction)). Compaction only removes events that are
   already archived and that every durable consumer has read, so it is safe
   to turn on under pressure. A stalled consumer holds it back:
   `FlyerbaseCompactionStalled` and the compactor's `pinnedBy` log line name
   it.
3. If compaction is on and the log is still full, grow the NATS volume:
   raise `jetstream.fileStore.pvc.size` in the NATS chart values
   ([`deploy/argocd/nats.yaml`](../deploy/argocd/nats.yaml)) (the storage class
   must allow volume expansion), and `nats.storage` in the environment
   values so the alerts compare against the new size.
4. Writes resume by themselves once there is space. There is nothing to
   replay: refused writes never reached the log.

Shortening `archive.compaction.keep` (default `168h`) frees space faster, but
realtime clients that were offline longer than that get a fresh snapshot
instead of the changes they missed.
