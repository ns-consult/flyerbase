# Operations runbooks

What to do when something goes wrong in a running environment. Each runbook
says how you notice, what still works, and the steps, in order.

The model behind all of them: the commit log (a JetStream stream per
database) is the source of truth. Postgres holds projections of it, which
can be rebuilt from the log and the archive ([projections](projections.md),
[archive](archive.md)). So losing Postgres loses no acknowledged write, and
losing the log is the one failure to guard against, with replicas and with
the archive.

`make drills` (after `make dev-up` and `make upgrade`) runs the lost node,
lost pod, lost database, failed upgrade, lost NATS volumes and Postgres backup runbooks on a kind cluster, `make zone-drill` the lost zone one, `make region-drill` the lost region one, and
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

## A lost zone

A zone is one of the data centers of a cloud region. An environment survives the loss of one
only if you set it up for that before. The chart's defaults have several copies of most
things, but nothing keeps them out of the same zone.

**Set it up.** You need nodes in three zones of one region:

| What | How | Then |
|---|---|---|
| NATS | [`deploy/zones/nats-values.yaml`](../deploy/zones/nats-values.yaml) for the NATS chart, before anything is stored | One of three servers in each zone |
| The Postgres operator | [`deploy/zones/cnpg-values.yaml`](../deploy/zones/cnpg-values.yaml) for its chart | Two, in different zones |
| Its backup plugin, if you use it | [`deploy/zones/barman-values.yaml`](../deploy/zones/barman-values.yaml) for its chart | Still one, that starts in another zone within seconds |
| An environment | [`values-zones.yaml`](../deploy/charts/flyerbase-env/values-zones.yaml) and `auth.keysSecret` | Two copies of each service and of Postgres, in different zones |
| The identity provider | [`deploy/zones/identity`](../deploy/zones/identity/kustomization.yaml) in place of `deploy/identity`, and one setting of Knative that it names | Two instances of Keycloak, of its database and of the Auth API, in different zones |

This has a price: the nodes, and traffic between zones. A pod that finds no node in the zone
it needs stays `Pending`, so each zone needs room. On a running environment, the first and
last of these restart NATS and Postgres.

**What to expect.** The target is that of the [objectives](observability.md#objectives): 99.9%
of requests in 30 days, a lost zone included. It rests on these steps, none of which needs
you:

- Kubernetes takes a node that went silent for lost after 40 to 50 seconds, depending on its version. Until then some
  requests go to pods that are gone, and time out.
- NATS elects new leaders within seconds. Two of three servers go on taking writes.
- If the zone had Postgres' primary, CloudNativePG promotes the other instance once the node
  counts as lost. Until then reads, queries and writes that need a document read first get
  `503`. The new primary may lack the last moments, and catches up from the log. No
  acknowledged write is lost.
- The operator does nothing for a database with backups while the backup plugin is away, not
  even a promotion. With the plugin's own defaults that takes more than five minutes if it was
  in the same zone. With the values above it starts elsewhere 10 seconds after its node counts
  as lost.
- After five more minutes Kubernetes starts the lost pods in the zones that are left.

So count on up to two minutes in which writes fail and up to four in which reads do.
`make zone-drill` measures it on a kind cluster whose three workers stand for zones: it kills
the one with Postgres' primary and the backup plugin while writing, and fails if either takes
longer or an acknowledged write is lost.

**What gets worse.** There is no third NATS server until the zone is back, since its volume is
there. Losing another one stops writes. Services with one copy are away for about six minutes:
the archiver, the console, the vector indexer, and the tool proxy, model gateway and sandbox
unless you raise their `replicas`. A function that had its only instance in the zone starts
anew with the next event or request. Sign-ins through Keycloak go on with the instance that is
left, also those that began at the other one. With `deploy/identity` as it is, a single
instance, new sign-ins wait. Who is signed in stays so.

**What to do.**

1. Check that writes work: the `503`s end. If they don't, look at
   `kubectl get cluster.postgresql.cnpg.io -A` for a primary and at
   `kubectl -n nats get pods -o wide` for two servers that are ready.
2. Take nothing else down. Don't drain nodes, upgrade or deploy until three NATS servers are
   back.
3. If pods stay `Pending`, `kubectl describe` says why. Mostly the zones that are left
   lack room: add nodes.
4. If a node's machine is gone for good but its `Node` object is still there, delete the object. Volumes
   move only within their zone.
5. When the zone is back, NATS and Postgres catch up by themselves. Pods stay where they are.
   `kubectl -n fb-{project}-{env} rollout restart deploy` spreads them again.

If the zone never comes back, delete the `PersistentVolumeClaim` and the pod of the NATS server
that was there, one server only. With new nodes in a third zone it starts there with an empty
volume and copies the log from the other two.

**Drains.** Each service with two copies or more has a `PodDisruptionBudget`, and so have NATS
and Postgres. `kubectl drain` takes one copy at a time and waits until the next one is ready.
That holds without the profile too.

## NATS servers are down

**How you notice.** `FlyerbaseStreamCopyMissing`: a stream has fewer copies up to
date than it should for 10 minutes. Writes and reads go on. Or
`FlyerbaseStreamWithoutLeader`: more than half of the copies are gone, so the stream
takes no writes and delivers no events, and writes get a `503` or a `504`. Reads and
queries go on from Postgres.

**Steps.**

1. `kubectl -n nats get pods -o wide` shows which server is down and on which node.
   `kubectl -n nats describe pod {pod}` says why it doesn't start: mostly there is no
   node with room, or its volume can't be attached.
2. If all servers run, ask NATS: `nats server report jetstream` shows the servers that
   see each other, and `nats stream info {stream}` the state of each copy. A copy that
   is behind and gets closer needs nothing but time.
3. A copy that doesn't catch up, on a server that is well: with the other copies up to
   date, `nats stream cluster peer-remove {stream} {server}` has a new copy made.
   Never do it while the stream has no leader.
4. Two or more servers lost their volumes: go to
   [all NATS volumes lost](#all-nats-volumes-lost).

Clients' retries bring the rest. What got a `504` may have been written, so read it
back first. The projection and the functions go on where they were.

## The projection is behind

**How you notice.** `FlyerbaseProjectionLag`: the slowest 1% of writes take over 5
seconds until reads and queries show them. Or `FlyerbaseProjectionStuck`: there are
events to apply, and none was for 5 minutes. No write is lost, but reads are old, and
a read with `minVersion` runs into its deadline.

**Steps.**

1. If `FlyerbaseStreamWithoutLeader` or `FlyerbasePostgresDown` fires too, start there.
2. `flyerbase projection status` shows each generation and how far it is.
3. Stuck: `kubectl -n fb-{project}-{env} logs -l app.kubernetes.io/name=flyerbase-data` has the
   reason, and the materializer tries again by itself. Mostly Postgres refuses: it is
   full, or it has no connection left. If one of the pods hangs, delete it, and
   another takes over.
4. Slow: Postgres is what limits it. Look at its CPU and disk, and for a query that
   runs for long: `select pid, now() - query_start, query from pg_stat_activity where
   state <> 'idle' order by 2 desc limit 5`. After a big import it is behind for a
   while, and that is no fault.
5. If what the projection holds is wrong and not just old, build a new one beside it
   ([projections](projections.md)).

## A bad deploy or bulk write changed documents

The log has every earlier version, so nothing is lost.

1. Stop what writes the wrong data: roll the function or the app back.
2. If it was one function revision, [`flyerbase repair`](repair.md) finds and corrects just
   its writes.
3. Otherwise build a [copy of the time before](projections.md#a-copy-of-an-earlier-time):
   `flyerbase projection copy -at 2026-12-30T09:00:00Z -from-archive`. The live database
   goes on meanwhile.
4. `flyerbase projection diff <copy> <collection>` lists what is different now. That has
   everybody's changes since then, the good ones too: choose the collections or documents.
5. `flyerbase projection copy-back <copy> <paths> -dry-run`, then without `-dry-run`. Each
   write is an ordinary one, so functions with a trigger on these documents run.
6. `flyerbase projection drop <copy>`.

## All NATS volumes lost

Replicas don't help when two of three servers lose their volumes at once: a
zone outage, deleted volumes, a mistake. The commit log then has to be
written back from its [archive](archive.md), so this needs
`archive.enabled`.

**What comes back.** Every write that reached the archive, at the version it
had. `If-Match`, transactions and `minVersion` work on those versions as
before.

- **Recovery point:** `archive.maxAge` (5 minutes by default), or 10,000
  events if they come faster. Writes made after the last copy are lost. Set
  it lower to lose less; each copy is one more file.
- **Recovery time:** reading the archive back and writing the log. With three
  replicas, 20,000 events took 0.3 s and the million sequences left free 7 s
  on one machine. Add the time to get NATS running, and to rebuild the
  projection. On CI's small test cluster, with 2,000 events, all of it takes
  a bit over a minute.

**What clients see.** A version from a lost write names nothing any more: a
write with it in `If-Match` is refused, and a read with it as `minVersion`
gets the document as it was restored. It never comes to stand for another
write, because the restored log goes on a million sequences later
(`-margin`). Listeners reconnect and get a fresh snapshot. A retry of a
request with an idempotency key from before the loss counts as a new
request.

**Accounts, flags, hosting releases, schedules, tasks** and the other
streams come back from the copies the archiver makes every 5 minutes
(`archive.state`, [what is copied](archive.md#everything-else-in-nats)).
What changed after the last copy is lost, and some of that matters:

- Somebody who was disabled, signed out everywhere or lost a role in those
  minutes has it back. Look for such changes and make them again before you
  let people in.
- An account made in those minutes is gone. A person who signs in again gets
  a new one, with another user ID.
- A task that finished after the copy runs a second time, with the same ID.
- Failed deliveries (the dead letters) are not copied.

`make drills` goes through all of this in CI: it deletes every NATS volume,
and looks for the documents, an account with a role, a disabled account that
has to stay refused, flags, a hosting release, a schedule and tasks.

**Steps.**

1. Stop every service of the environment, before NATS is back if you can: a
   service that finds no log makes an empty one, and takes creates over
   documents that exist.
   `kubectl -n fb-{project}-{env} get deploy` shows the replicas to go back
   to, then `kubectl -n fb-{project}-{env} scale deploy --all --replicas=0`.
   Pause Argo CD's sync first.
2. Get NATS running again with empty volumes. If broken volumes are left:
   scale the StatefulSet to 0, delete its volume claims, and scale it back.
   Other environments on the same NATS need the same steps.
3. Write each database's log back, from where NATS and the bucket can be
   reached (such as through `kubectl port-forward`). `-dry-run` first shows
   what is there and what is lost.

   ```sh
   export S3_ACCESS_KEY_ID=... S3_SECRET_ACCESS_KEY=...
   flyerbase log restore -project acme -env prod -shards 1 -replicas 3 \
     -s3-endpoint https://storage.googleapis.com -s3-bucket fb-acme-prod-log
   # FB_ACME_PROD_DB_DEFAULT: wrote 8120 of 48211 archived events, up to 48230; new events start at 1048260
   #   the documents are as of 2026-12-29T18:52:40Z
   #   lost: the log was last seen at 48259, so events 48231 to 48259, and any after, never reached the archive
   #   triggers go on where they stood: on-post-created
   ```

   `-shards` is `data.shards`. Of events older than `-keep` (168h) it writes
   each document's latest, as [compaction](archive.md#compaction) would
   leave them. Cut short, run it again: it goes on where it stopped. If a
   service has written to the new, empty log already, it refuses;
   `-replace` deletes those writes.
4. Write the other streams back, also before any service runs:

   ```sh
   flyerbase state list -project acme -env prod \
     -s3-endpoint https://storage.googleapis.com -s3-bucket fb-acme-prod-log
   flyerbase state restore -project acme -env prod \
     -s3-endpoint https://storage.googleapis.com -s3-bucket fb-acme-prod-log
   # FB_ACME_PROD_AUTH: 1204 events, as of 2026-12-29T18:55:02Z
   # FB_ACME_PROD_CONFIG: 12 events, as of 2026-12-29T16:20:01Z
   ```

   `-at` takes the copies from before a time, for when it is a mistake you
   go back on. `-replicas` changes how many NATS servers hold each stream. It
   refuses a stream that has events other than the copy's; `-replace` deletes
   them. Cut short, run it again. NATS has to be the version that made the
   copies, or a newer one.
5. Start the services again, with the replicas from step 1.
6. If Postgres survived, its projection still shows the lost writes. Build it
   again and switch without comparing, then drop the old one:
   `flyerbase projection -project acme -env prod -shards 1 rebuild -force`.
   Without Postgres, follow [Postgres lost](#postgres-lost); the projection
   is built from the restored log.
7. Erasures: a completed one is gone from the archive too if the worker ran
   with the archive, so its data doesn't come back. One that was asked for
   but not completed goes on by itself, from the ledger that step 4 brought
   back. Then run `flyerbase erase reapply` with the time of the oldest copy
   you restored: the copies can hold accounts that were erased after it
   ([erasure](erasure.md#after-restoring-a-backup)). A request made after the
   ledger's copy has to be asked for again.
8. Check that the archiver runs: it refuses a log that ends before the
   archive does, and says so in its log.

**Function triggers** go on from where they stood when the archiver last
saved it, at most a minute before the loss. Events since then can come a
second time, with the same event id. An archive written before triggers were
saved has no positions: then they start with new events, and one with a start
time in its configuration gets every restored event from the beginning.
Restored events carry the time of the restore in the stream (the events
themselves keep theirs), so use `-from-archive` to replay from a time before
it.

## A whole region lost

Everything is gone at once: the cluster, NATS, Postgres and the buckets of the region. The
environment is built again somewhere else, from what was kept outside of the region. It can
only come back if all of this is there **before** the loss:

| What | Where it has to be |
|---|---|
| The archive bucket (`log/` and `state/`), and the bucket with files | Copied to another region by your provider: a dual-region or multi-region bucket, or replication to a second bucket. Copy the objects' metadata too: each file's mark is in it |
| The chart's values, the ruleset, indexes, functions and sites | A repository |
| Secrets: the Auth API's signing keys (`auth.keysSecret`), the keys of the buckets, those of NATS, push and upstream providers | A secret manager that isn't in the region. With a new signing key everybody has to sign in again |
| The identity provider's database | Its [daily dump](#the-identity-providers-database-lost), in a bucket that is copied as well |

A backup of Postgres isn't needed. It may hold writes that the log has lost, so build the
projection from the log.

**What comes back is of different moments.** The documents end with the last file of the
archive that reached the other region, accounts and tasks with the last copy of their
stream, and files with what the bucket's replication had done. So a document can name a
file that isn't there, and a file that was deleted can be back. Nothing fails because of
that, so look for it: step 5.

**Steps.**

1. Get a cluster with the operators and NATS running, with empty volumes. Don't install the
   environment yet: a service that finds no log makes an empty one.
2. Point `flyerbase` at the copied buckets, or copy them to the buckets that the
   environment will use, with their metadata.
3. Write the logs back, as in steps 3 and 4 of [All NATS volumes lost](#all-nats-volumes-lost):
   `flyerbase log restore`, then `flyerbase state restore`. Keep what they print. Both say
   of when their data is (`as of`), and that is the difference to look out for.
4. Make the namespace, the secrets, and the ruleset and indexes from the repository, then
   install the chart with the kept values. Leave `postgres.recovery.serverName` empty, and give
   `postgres.backup.serverName` a new name. Keep people out until step 6 is
   done: leave the DNS or the edge as it is.
5. Compare the files with what is recorded of them:

   ```sh
   flyerbase storage check -project acme -env prod -s3-endpoint https://storage.googleapis.com
   # missing       uploads/users/01J.../a.png, recorded 2026-12-31T08:48:24Z
   # returned      uploads/users/01J.../b.png, recorded 2026-12-31T08:48:20Z, in the store since 2026-12-31T08:49:04Z
   # 48211 files are as recorded; missing 1, older 0, returned 1, newer 0, unrecorded 0, unregistered 0
   ```

   Delete files that are `returned` again: somebody wanted them gone. `missing` and `older`
   ones are lost. Tell the people whose they are, or take them from another copy.
   [What each word means](storage.md#comparing-files-with-their-records).
6. Go through steps 7 and 8 of [All NATS volumes lost](#all-nats-volumes-lost): people who were
   erased, disabled or lost a role after the copy, and whether the archiver runs. Then try it:
   sign in, read a document that you may and one that you may not, write one, and see that
   waiting tasks are delivered.
7. Let people in: move the DNS name.

`make region-drill` goes through this in CI on a small cluster. It keeps its own record of
every acknowledged write outside of the cluster, copies files and documents at different
moments, deletes the environment, every NATS volume and the store, and builds them again
from the copy. It fails if a copied write is gone, if a document names a lost file and
`storage check` doesn't say so, if somebody can read more or less than before, or if a
waiting task isn't delivered. It prints how many of the last writes were lost and how long
it took. It has a small amount of data and a cluster that is there already: add the time to
make yours, to copy the buckets and to rebuild a projection of your size.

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

## Postgres failed over or its replica is behind

**`FlyerbasePostgresFailover`.** Another instance is the primary since less than 10
minutes. Services connect again by themselves, and nothing acknowledged is lost. Look for the
reason: `kubectl -n fb-{project}-{env} describe cluster.postgresql.cnpg.io` lists what
the operator saw. A node upgrade does this too, and then all is well.

**`FlyerbasePostgresReplicaBehind`.** The replica is over a minute behind. Reads don't
use it, but a failover would wait for it. `kubectl cnpg status {release}-pg` shows by how much and if it
still gets the primary's changes. If its log says that a WAL segment has been removed
already, delete the replica's pod and its volume, and the operator makes a new one.

**`FlyerbasePostgresDown`.** An instance runs, but Postgres in it hasn't answered for 5
minutes. Its log says why: a full volume, too little memory, or a WAL that it can't
replay. With another instance, the operator fails over. With only this one, go to
[Postgres lost](#postgres-lost). A database whose pod can't start at all has no
metrics: then `FlyerbasePodNotStarting`, `FlyerbaseServiceErrors` and
`FlyerbaseProjectionStuck` tell of it.

## Restore Postgres from a backup

With `postgres.backup.enabled`, CloudNativePG keeps base backups and WAL in
object storage ([setup](erasure.md#postgres-backups)). A restore is faster
than a rebuild for a big log. The restored projection records the log
sequence it had applied, and the data service resumes from there, so every
write after the backup is applied again from the log. Compaction may have
removed older versions of a document since then; replaying its latest
version gives the same result.

1. Delete the broken cluster and its volumes, as in step 1
   [above](#postgres-lost). The backups are in the bucket and stay.
2. Make it again from the backup. Name the folder to read,
   `{release}-pg` unless `postgres.backup.serverName` was set, and a new one
   for the backups from now on, since a database can't write into the
   folder of another:

   ```yaml
   postgres:
     backup:
       serverName: acme-prod-pg-2
     recovery:
       serverName: acme-prod-pg
       # targetTime: 2026-12-29T14:00:00Z   # only up to here
   ```

   Sync the environment, or `helm upgrade`. Leave these values in
   afterwards: `recovery` is only read when a database is made.
3. Wait until it is ready, and restart the services so that they pick up its
   credentials: `kubectl -n fb-{project}-{env} rollout restart deploy`.
4. Take a base backup now. Until then there is none of the new database:

   ```sh
   kubectl cnpg backup {release}-pg -n fb-{project}-{env} \
     --method plugin --plugin-name barman-cloud.cloudnative-pg.io
   ```

5. Run `flyerbase erase reapply` with the time of the backup, or the target
   time ([erasure](erasure.md#after-restoring-a-backup)).
6. Delete the old folder from the bucket within 30 days of the restore.
   Retention only looks after the folder in use, so the old one would keep
   erased people's data for good.

`make drills` goes through steps 1 to 4 on a real backup in CI, checks that
every acknowledged write reads back, and prints how long it took.

## The identity provider's database lost

Accounts, roles and blocks live in NATS. Who proves to be whom lives in the
identity provider: with Keycloak as in
[`deploy/identity`](../deploy/identity/README.md), its database holds
passwords, links to Google and others, the realm's settings and the keys it
signs with. Without it nobody signs in, and a new, empty one gives everybody
another identity, which Flyerbase takes for another person.

**Before.** Switch the daily backup on: `backup.enabled` in the chart, or with
`deploy/identity` as below. It writes seven files, one a weekday,
to a bucket you choose, which can be in another region:

```sh
kubectl -n identity create secret generic keycloak-backup \
  --from-literal=S3_ENDPOINT=https://storage.googleapis.com --from-literal=S3_REGION=europe-west1 \
  --from-literal=S3_BUCKET=acme-identity-backup \
  --from-literal=S3_ACCESS_KEY_ID=... --from-literal=S3_SECRET_ACCESS_KEY=...
kubectl apply -k deploy/identity/backup
kubectl -n identity create job first-backup --from=cronjob/keycloak-backup   # try it now
```

For Cloud Storage those are an HMAC key's two halves. **Whoever can read the
bucket can sign in as anybody:** a dump holds the realm's private keys, the
Google client's secret and password hashes. Give it a bucket of its own.
Turn versioning off, or delete old versions within 7 days, so that erased
people's data ends inside the [30 days](erasure.md). If the job stops running,
its last files stay: a lifecycle rule that deletes files after 14 days sees
to that.

`kube_cronjob_status_last_successful_time{cronjob="keycloak-backup"}`
(kube-state-metrics) is when it last worked. Alert when that is more than
26 hours ago.

**What a restore loses.** Up to a day of changes. Somebody who first signed
in since then gets a new identity at Keycloak and with it a new account.
Somebody who was blocked in Flyerbase stays blocked, because that is in NATS;
somebody blocked in Keycloak alone since then has to be blocked again.

**Steps.**

1. Stop Keycloak, after pausing Argo CD's sync:
   `kubectl -n identity scale deploy/keycloak --replicas=0` with
   [the chart](identity-provider.md), or `kubectl -n identity delete ksvc keycloak` with
   `deploy/identity`. The people who are signed in
   can go on until their Flyerbase sign-in ends.
2. Make the database anew. If a broken one is left, delete it first with
   `kubectl -n identity delete cluster.postgresql.cnpg.io keycloak-db`, which
   deletes its volume too.

   ```sh
   # with the chart
   helm -n identity get manifest identity |
     awk '/^# Source: /{p=/templates\/database.yaml/} p' | kubectl -n identity apply -f -
   # with deploy/identity
   kubectl apply -n identity -f deploy/identity/keycloak-db.yaml
   # then
   kubectl -n identity wait --for=condition=Ready cluster.postgresql.cnpg.io/keycloak-db --timeout=5m
   ```

3. Set `DUMP` in `deploy/identity/backup/restore.yaml` to the weekday to
   restore, in UTC, and run it. It writes all of the dump or nothing, and
   refuses while Keycloak is connected.

   ```sh
   kubectl -n identity delete job keycloak-restore --ignore-not-found
   kubectl apply -f deploy/identity/backup/restore.yaml
   kubectl -n identity logs -f job/keycloak-restore -c restore
   # restored: 2 realms, 1204 users
   ```

4. Start Keycloak: let Argo CD sync again, or
   `kubectl -n identity scale deploy/keycloak --replicas=2`, or
   `kubectl apply -k deploy/identity`. It has to be the version that made the
   dump, or a newer one.
5. People who were erased since the dump are back in Keycloak. Ask for them
   again with `flyerbase erase reapply` and the time of the dump
   ([erasure](erasure.md#after-restoring-a-backup)).

`make identity-drill` goes through this in CI, with the chart: the same person signs in
again, with the same uid, and the realm signs with the same keys.

## A backup is late or fails

**How you notice.** One of the alerts below. Nothing is broken for users, but
a loss now would cost more than it should. How old each copy is at this
moment: `flyerbase_archive_age_seconds`, `flyerbase_state_backup_age_seconds`
and `time() - barman_cloud_cloudnative_pg_io_last_available_backup_timestamp`.

**`FlyerbaseArchiveStale`, `FlyerbaseArchiveBehind`, `FlyerbaseStateBackupStale`.** The log of the pod
that makes the copies (`flyerbase-archiver`) has the reason, as `archiver
stopped; restarting` or `state backup`:

1. The bucket refuses: check its name, that it is there, and the key in
   `archive.s3.credentialsSecret`. The copies go on by themselves once it answers.
2. `the commit log is behind its archive` or `not copied. Restore it`: the
   stream was lost and made again. Restore it
   ([all NATS volumes lost](#all-nats-volumes-lost)); don't delete the archive.
3. No error: the stream grows faster than it is copied. Give the pod more CPU.

**`FlyerbaseBackupUnreported`.** The pod is gone or can't start:
`kubectl -n fb-{project}-{env} describe pod -l app.kubernetes.io/name=flyerbase-archiver`.
If the archive was turned off or the environment removed on purpose, the
alert ends by itself after a day.

**`FlyerbasePostgresBackupFailed`, `FlyerbasePostgresBackupStale`.**

1. `kubectl -n fb-{project}-{env} get backups.postgresql.cnpg.io` lists the runs, and
   `describe` on the last one says why it failed: mostly no access to the bucket.
2. No run at all since the last good one: check that the ScheduledBackup
   isn't suspended and that the plugin runs in `cnpg-system`. An environment
   whose database sleeps (`postgres.hibernate`) has no backups while it does.
3. Take one now rather than wait for the next night:
   `kubectl cnpg backup {release}-pg --method plugin --plugin-name barman-cloud.cloudnative-pg.io`.

**`FlyerbasePostgresWALArchiveFailing`.** A restore would end at the last
segment that got out, and Postgres keeps every later one, so its volume fills
up. The primary's `plugin-barman-cloud` container logs the reason. Restore
access to the bucket; Postgres then sends what it has kept.

## A service answers with errors

**`FlyerbaseServiceErrors`.** Over 5% of the answers of a service, and more than 10 in
5 minutes, have a 5xx status.

1. If an alert about NATS or Postgres fires too, start there: most services answer
   `503` without them.
2. `kubectl -n {namespace} logs -l app.kubernetes.io/name={service} --since 10m` has the
   reason. A trace
   shows which service behind it failed ([observability](observability.md)).
3. If it started with a deploy, go back:
   [a failed upgrade](#a-failed-upgrade).

**`FlyerbaseServiceDown`.** The pod runs, but its `/metrics` hasn't answered for 5
minutes. `kubectl -n {namespace} describe pod {pod}` shows if its probes fail too. If
they do, the pod hangs, and Kubernetes starts it again; save its log first. If they
don't, Prometheus isn't let in: look at the environment's network policies.

## A pod crashes or doesn't start

These alerts need kube-state-metrics ([observability](observability.md#pods-that-crash)).
The name of a function's pod starts with the name of the function.

**`FlyerbaseContainerCrashLoop`.** `kubectl -n {namespace} logs {pod} -c {container}
--previous` has its last words. If it started with a deploy, go back:
[a failed upgrade](#a-failed-upgrade), or the last good image of the `Function`. Events
for a function wait and are tried again meanwhile, up to its `maxDeliver`.

**`FlyerbaseContainerOutOfMemory`.** Give it more memory: `resources` in the environment's
values, or of the `Function`. If it needs more each day, it is a leak. For Postgres, look for a query
that sorts a lot before you give it more.

**`FlyerbasePodNotStarting`.** `kubectl -n {namespace} describe pod {pod}` ends with the
reason: no node has room (`Insufficient cpu`), its volume can't be attached, or its image
can't be pulled.

## Events or tasks don't get to their function

To follow one operation, or see which functions are behind and why, without a way into the
cluster: [the diagnostic tools](observability.md#finding-out-why-something-is-stuck).

**`FlyerbaseEventsDeadLettered`.** A function rejected an event or failed at every
attempt. `flyerbase functions failed -function {trigger}` lists them with the reason and
the status. Correct the function, then run
`flyerbase functions resend -function {trigger}`
([dead letters](functions.md#dead-letters)). They are kept for 14 days.

**`FlyerbaseTasksWaiting`.** The oldest task of a queue has waited for half an hour.
`flyerbase tasks list {queue}` shows the tasks, and `flyerbase functions status` if a
dispatcher runs, how many are being worked on, and how many are in a second attempt.

1. `no function`: no function listens to this queue. Deploy it, or
   [delete the tasks](functions.md#task-queues).
2. Many second attempts: the function fails. Read its log.
3. All of `concurrency` is in use and the function is well: raise `concurrency` or
   `rateLimit`, if what the function calls can take it.

## A schedule didn't fire

**How you notice.** `FlyerbaseScheduleLate`: a schedule's time passed 3 minutes ago
without an event.

1. NATS fires schedules. If an alert about NATS fires too, start there. The time that
   was missed comes once the stream has a leader again.
2. `flyerbase schedules list` shows when each one is due. If one is wrong, apply
   its file again.
3. If the work can't wait, start it by hand with `flyerbase schedules run {name}`
   ([schedules](functions.md#schedules)).

If the event came and the function did nothing, look at
[its dead letters](#events-or-tasks-dont-get-to-their-function).

## A certificate isn't renewed

**How you notice.** `FlyerbaseCertificateNotRenewed`: cert-manager should have had a new
one 6 hours ago. The old one works, mostly for weeks. `FlyerbaseCertificateExpiring`: it
ends in less than 3 days, and then browsers and apps refuse the host.

1. `kubectl -n {namespace} describe certificate {name}` names its newest
   CertificateRequest. `kubectl -n {namespace} get challenges,orders` shows how far that
   is, and `describe` on the challenge says what is wrong.
2. Mostly the host no longer points at the edge, or port 80 doesn't let
   `/.well-known/acme-challenge/` through ([your own domains](edge.md#your-own-domains)).
3. `too many certificates` is the limit of the issuer. Wait for the time that it names,
   and don't delete the Secret with the old certificate meanwhile.
4. Once that is corrected, `cmctl renew -n {namespace} {name}` tries at once.

## A deploy or a node upgrade

There is nothing to do: a service that is told to stop finishes what it has
begun ([`internal/drain`](../internal/drain)). To raise NATS, Postgres, Knative or another
of the programs under Flyerbase, follow [upgrades.md](upgrades.md).

1. For 5 seconds it goes on taking requests, because Kubernetes sends some
   to a stopping pod until every node knows about it. Each answer closes its
   connection, so clients move to another pod.
2. Then it takes no more, ends open listeners, which reconnect and resume,
   and gives the requests in flight up to 10 seconds.

That fits in the default `terminationGracePeriodSeconds` of 30. A service
that gives requests longer needs a longer one. `make upgrade` restarts every
service at once and fails if one request goes unanswered.

Some answers take longer, and the chart gives their services more time:
`modelgw.graceSeconds` (600), `tools.graceSeconds` and `sandbox.graceSeconds`
(180 each). The desk and the Firestore endpoint finish the requests they
have, but stop taking new ones at once.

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
