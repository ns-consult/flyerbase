# Operations runbooks

What to do when something goes wrong in a running environment. Each runbook
says how you notice, what still works, and the steps, in order.

The model behind all of them: the commit log (a JetStream stream per
database) is the source of truth. Postgres holds projections of it, which
can be rebuilt from the log and the archive ([projections](projections.md),
[archive](archive.md)). So losing Postgres loses no acknowledged write, and
losing the log is the one failure to guard against with replicas.

`make drills` (after `make dev-up` and `make upgrade`) runs the lost node,
lost pod, lost database and failed upgrade runbooks on a kind cluster, and
checks that every acknowledged write survives. CI runs it in the upgrade
job.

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

## A lost node

**NATS.** The commit log streams have `nats.replicas` copies (3 by
default). Losing one NATS server, or its node, loses no acknowledged write.
If it led a stream, a new leader is elected within a few seconds. Appends
during the election are retried by the commit log; a client may see a `504`
(the outcome is unknown, so read the document back before retrying) or a
`503`. When the pod comes back with its volume, it catches up by itself. If
its volume is gone too, the new server resyncs from the other two. Nothing
needs doing unless two of three are down: then the streams lose their
quorum and refuse writes until one returns. Reads keep working from
Postgres.

**Postgres.** CloudNativePG fails over to a replica when there is one
(`postgres.instances` of 2 or more). With one instance, the Data API answers
`503` until the pod is back (writes check rules against stored documents
too). Nothing acknowledged is lost, and the projection catches up from the
log when Postgres returns.

**A Flyerbase service pod.** Every service is stateless; the Deployment
replaces the pod. The projection's position is in Postgres, so a new
materializer resumes from where the last one stopped.

## Postgres lost

Postgres holds only projections (documents, indexes, vector indexes), all
rebuilt from the commit log and the archive. To recover from a lost or
corrupt database:

1. Delete the broken cluster and its volumes:
   `kubectl -n fb-{project}-{env} delete cluster.postgresql.cnpg.io/{release}-pg`
   and `kubectl delete pvc -l cnpg.io/cluster={release}-pg`.
2. Re-create it from the chart: sync the environment in Argo CD, or
   `helm upgrade {release} ... --reuse-values`.
3. Restart the services so they pick up the new database's credentials:
   `kubectl -n fb-{project}-{env} rollout restart deploy`.
4. The data service creates projection generation 1 and replays the archive,
   then the stream. Until it has caught up, reads and queries see only part
   of the data; a read with `minVersion` waits for its version.
   `flyerbase projection status` shows the lag.

Replay time grows with the log; for a big one, restoring a backup is faster.

## Restore Postgres from a backup

With `postgres.backup.enabled`, CloudNativePG keeps base backups and WAL in
object storage (Barman Cloud plugin). Restore into a new cluster with a
`bootstrap.recovery` section naming the backup's ObjectStore (see the
[CloudNativePG recovery guide](https://cloudnative-pg.io/documentation/current/recovery/)),
then point the environment at it. The restored projection records the log
sequence it had applied, and the data service resumes from there, so every
write after the backup is applied again from the log. Compaction may have
removed older versions of a document since then; replaying its latest
version gives the same result.

## A deploy or a node upgrade

There is nothing to do: a service that is told to stop finishes what it has
begun ([`internal/drain`](../internal/drain)).

1. For 5 seconds it goes on taking requests, because Kubernetes sends some
   to a stopping pod until every node knows about it. Each answer closes its
   connection, so clients move to another pod.
2. Then it takes no more, ends open listeners, which reconnect and resume,
   and gives the requests in flight up to 10 seconds.

That fits in the default `terminationGracePeriodSeconds` of 30. A service
that gives requests longer needs a longer one. `make upgrade` restarts every
service at once and fails if one request goes unanswered.

This covers the Auth API, the console, the data service, the realtime
gateway, rollouts, rules, storage, the model gateway and agents. Config,
hosting, messaging, tools, the sandbox and the Firestore endpoint finish the
requests they have, but stop taking new ones at once.

## A failed upgrade

`helm upgrade --wait` (or an Argo CD sync) fails when the new pods don't
become ready, such as on an image that can't be pulled or a crash at start.
The old pods keep serving: with the default rolling update, a Deployment of
up to three replicas removes no old pod before its replacement is ready (a
quarter of a bigger one may go). The upgrade test
([`hack/upgrade.sh`](../hack/upgrade.sh)) checks that data written by the
previous version stays readable.

1. `helm -n fb-{project}-{env} history {release}` shows the failed revision
   and the last good one.
2. `helm rollback {release} {good revision} --wait`, or revert the commit in
   the environment's Git repository and let Argo CD sync it.
3. Read the failing pods' logs (`kubectl logs deploy/... --previous`) before
   trying again.

Nothing is lost: the failed revision's pods either never started or never
served.
