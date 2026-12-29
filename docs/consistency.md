# Consistency under failures

Flyerbase makes a few promises about your data. This page says what they
are, how the tests check them while parts of the system fail, and what the
tests found. How to use the promises in an app, over several documents, is in
[Consistency across aggregates](consistency-across-aggregates.md).

## What is promised

- **An acknowledged write is never lost.** Once the commit log acknowledges
  an append, it is in the log at the version it was acknowledged with, even
  if the stream leader dies right after.
- **A write is never applied twice.** A client that retries after a lost
  ack reuses the event id, and the log keeps one copy.
- **Compare-and-set never loses an update.** An append that expects version
  `v` lands only if the document is at `v`. A conflict means the append did
  not land.
- **The Data API keeps those promises for apps.** `If-Match` (and
  transactions) never lose an update; `If-Match` with the version a client's
  own write returned is not refused unless someone else wrote; a write
  without `If-Match` never fails with a conflict; a read-only transaction
  never commits a read that was already overwritten.
- **The projection never claims more than it shows.** When the projection
  says it has applied sequence `n` (what `WaitFor` and read-your-writes rely
  on), every event up to `n` is visible, and an atomic batch is visible whole
  or not at all. Its applied sequence never goes backwards.
- **The leader's read is linearizable.** `commitlog.Log.Latest` reflects
  every write acknowledged before the read started. `Log.Current` may be
  answered by a follower that is a moment behind; it never shows a version
  that was not written. Writes may use it as their precondition, because
  the leader checks the precondition again. The exception is a network
  partition that cuts the leader off from the other servers (see
  [Limits](#limits)).

## How it is tested

`internal/faults` is a small Jepsen-style harness that runs under
`go test`:

- `faults.Cluster`: a JetStream cluster of in-process `nats-server` nodes
  that keep their ports and stores across restarts. Tests kill nodes,
  restart them and make stream leaders step down.
- `faults.Proxy`: a TCP proxy in front of each node. It cuts connections,
  refuses new ones, adds latency, and swallows replies so that a request is
  applied but its ack never arrives.
- `faults.History` and `faults.RegisterModel`: every client operation is
  recorded with its start and end time, and the history is checked with
  [Porcupine](https://github.com/anishathalye/porcupine) against a model of
  per-document compare-and-set registers. Operations whose outcome the client
  never learned (timeouts) are settled from the log afterwards: if the event
  is there, it counts as having happened at some point after it started.

`TestAppendUnderFailures` (`internal/commitlog`) runs six clients writing
three contended documents through the proxies, while a nemesis kills the
stream leader or a follower, steps the leader down, drops acks or cuts every
connection, one fault at a time. After healing the cluster it checks that
every acknowledged append is in the log exactly once at its version, that no
append reported as a conflict is in the log, that each document's log is a
chain of compare-and-set writes with no lost update, and that the whole
history is linearizable.

`TestMaterializerUnderFailures` (`internal/projection`) runs two
materializers, as two `flyerbase-data` pods do, against a three-node cluster
and a Postgres reached through a proxy. Writers append single events and
three-document batches while the nemesis crashes a materializer, cuts or
refuses its Postgres connections, cuts its NATS connections or kills the
stream leader. An observer takes repeatable-read snapshots of the projection
every 20 ms and checks the promises above; after healing, every document must
match its last event in the log.

`TestWritesUnderFailures` (`internal/dataapi`) runs five clients against the
Data API, with the commit log's cluster failing as in the commit log test.
They increment a shared counter by read and `If-Match` (and then check that a
read-only transaction claiming the version they overwrote is refused), write
a document only they write with `If-Match` on their own last version, and
write without `If-Match`. The counter must end between the acknowledged
increments and those plus the ones whose outcome was unknown.

## Seeds and running it longer

Each fault test runs once per seed, as subtests named `seed=N`. A seed
fixes the fault schedule and the workers' choices (the timing still
varies). On every change the tests run a fixed set of seeds, which
includes every seed that has found a bug, for 4 seconds each, so a change
elsewhere does not fail on an interleaving nobody has seen. A pull request
that changes the commit log, projection, Data API, realtime or the fault
harness also gets two random seeds.

New interleavings are looked for in the nightly `faults-soak` workflow:
30 random seeds per test, 15 seconds each (both can be set when run by
hand). Each failed seed opens an issue with the test, the seed, the
command that replays it and its log. Once the bug is fixed, add the seed
to the test's fixed list.

```sh
FLYERBASE_FAULTS_SEED=1798020880277309935 go test -count=1 -v -run '^TestRetriedTransactionsUnderFailures$' ./internal/dataapi  # replay one seed
FLYERBASE_FAULTS_RANDOM=20 FLYERBASE_FAULTS_DURATION=30s go test -run UnderFailures -timeout 60m ./internal/commitlog ./internal/projection ./internal/dataapi
```

When the history is not linearizable, the test writes Porcupine's
visualization (HTML) and the raw history (JSON) to `FLYERBASE_FAULTS_OUT`,
or the temp directory. When a counter is off or progress is too low, the
Data API tests print what each worker was doing and its last errors.

## What the tests found

- **Spurious conflicts on a replicated log.** A clustered JetStream stream
  refuses an expected-sequence check on a subject that has another message
  in flight (error 10164, "wrong last sequence", with no sequence), and it
  can keep refusing for a moment after that message was acknowledged. The
  log reported these as conflicts although nothing else had written the
  document. Appends and batches now retry such refusals for a few
  milliseconds; a real mismatch (10071) is still a conflict. That was not
  enough when a write could not be replicated for a while, as when the
  leader has lost its followers: after about 150 ms the refusals were again
  reported as a conflict. They now count as failed attempts, and a write
  that never gets through fails with "not committed, safe to retry" (503).
  `TestBusyIsNotAConflict` holds a document busy by stopping the followers.
- **Conflicts for writes that named no version.** Such a write is built again
  when its document has moved, up to 20 times, but it did so without a pause.
  All 20 tries could be over in some 100 milliseconds, less than a log can take
  to catch up after a change of leader, and the client got a 409 that it had not
  asked for. The tries now wait, longer each time, for up to about 2 seconds. A
  write or batch that still doesn't get through fails with "not committed, safe
  to retry" (503). `TestAWriteOutlastsRefusals` and
  `TestAWriteThatNeverCatchesUp` hold them to it.
- **Batches refused for reasons that pass.** When the answer to a batch's
  first message, or to its commit, took more than 2 seconds, the log sent the
  batch again while the stream still had it open. The stream then drops it as
  incomplete (error 10176) and writes nothing, and the client got a 500. A
  stream also takes at most 50 batches at a time, so of 200 sent at once 148
  failed the same way (error 10210). Batches now try again after both, and
  one that never gets through fails with "not committed, safe to retry"
  (503). `TestBatchAfterALateAnswer` and `TestMoreBatchesThanAStreamTakes`
  hold them to it.
- **Certain refusals reported as a 500.** Some seconds after a server has lost
  the others, it answers message gets with "temporarily unavailable" (error
  10008), while the stream leader still refuses writes to a busy document. A
  write that had only been refused then asked whether it had landed, and
  passed on that error as a 500, for about 13 seconds. Now only a write with
  an unanswered attempt asks, since a refused one can't have landed. A write
  that JetStream only refuses, or that finds no leader, fails with "not
  committed, safe to retry" (503). A batch refused because its own unanswered
  attempt was still being replicated (error 10158) also got a 500, as if it
  were settled; its outcome is now unknown (504). `TestRefusedWithoutQuorum`
  checks both, and that the refused writes are not in the log afterwards.
- **Stale reads from followers.** The commit log streams allow direct gets,
  which any replica answers. About one read in 500 under load trailed the
  latest acknowledged write. Checking whether an ack-lost append had landed
  used such a read, so it could call a committed write a conflict. That
  check now asks the leader, and `Log.Latest` gives callers a read that
  cannot trail.

- **The projection skipped events after a failure.** Every pod's
  materializer shared one durable consumer, and a batch that failed to apply
  was Nak'd while the loop carried on with later events. Acknowledging a
  later event (the consumer acks all events up to it) also acknowledged
  events that were delivered to another pod, or Nak'd, and not yet applied.
  For a while, or until the ack wait ran out, the projection reported a
  sequence it had not fully applied and showed parts of atomic batches. Now
  one materializer per generation (or shard) applies at a time, holding a
  Postgres advisory lock on the connection it applies with; each turn resets
  the consumer to just after the applied sequence, checks that delivery
  sequences have no gaps, and ends at the first failure.

- **Spurious conflicts and stale confirmations in the Data API.** The Data
  API read the document from any replica before a write, and used that
  version as the append's precondition. A write without `If-Match` failed
  with 409 whenever another write landed in between (over a thousand in an
  eight-second run with five clients); a write with `If-Match` got 409
  when a lagging replica had not yet seen the client's own previous write;
  and a read-only transaction could commit against a replica that had not
  seen a write the client had already been told about. Writes without a
  precondition are now rebuilt and retried (reading from the leader), a
  mismatch with `If-Match` is checked against the leader before it is
  refused, and read-only transactions check against the leader.
- **An unknown outcome reported as a conflict.** After a lost ack, an
  append asks the leader whether its earlier attempt landed. When that
  check itself failed (the leader was being replaced, or the request ran
  out of time), the append answered "conflict", which tells the client a
  write failed that may in fact have committed. A write without `If-Match`
  that ran out of time between retries was reported the same way. Both now
  return the underlying error, so the client sees an unknown outcome
  (a timeout or 503), not a 409. Found by the nightly soak's seed
  1798003321340682534, which failed about one run in three before the fix.
- **Half a transaction visible after a slow delivery.** The projection
  never splits an atomic batch, but it waited only 2 seconds for the rest
  of one and then applied what it had, on the assumption that compaction
  had removed the rest. A cut connection or a new consumer leader can hold
  delivery back for longer, so readers briefly saw two of a batch's three
  writes (seed 1798004458537291388, in CI). Now, when the wait runs out,
  the materializer asks the stream leader whether the next member is still
  there; if it is, the turn starts again from the applied sequence, and
  only a remainder the stream no longer holds is skipped.
- **A projection that stopped for good.** A materializer gave up, rather
  than retried, when it could not look up its consumer. During a leader
  election that lookup times out, so one badly timed election left the
  projection behind until the pod restarted, and reads that wait for a
  version timed out (a CI run acknowledged only 14 increments where a
  normal run gets hundreds). Every failure is now retried with backoff.

- **Transaction runners applied unknown commits twice.** Firestore's SDKs
  run a transaction's function again after a commit whose outcome is
  unknown, so an increment whose first commit had landed was applied
  twice. Writes and commits now take an idempotency key (see
  [Repeating a write safely](data-api.md#repeating-a-write-safely)): the
  log's message ids are derived from it, so a repeat of a commit that
  landed is refused by the log and answered with the first commit's
  result. `TestRetriedTransactionsUnderFailures` runs increments the way
  the runners do, settling unknown commits by repeating them with the key,
  and checks that both counters equal the increments that committed; with
  a new key on each repeat, as without this, it fails.
- **A projection stalled for 30 seconds after a lost pull.** The
  materializer consumes with pull requests, which live on the consumer
  leader. One lost with its leader (a step-down, a killed server) was
  noticed only after two missed heartbeats, 15 seconds each by default,
  so a CI run applied nothing for a whole seed (seed 1, "projection
  applied 0 of log head 592"). The materializer now asks for a heartbeat
  every second.
- **A committed transaction reported as a conflict.** When a repeat with
  the key failed its precondition just as the caller's deadline ran out,
  the check for an earlier committed attempt was skipped and the conflict
  was returned as final. A runner told "conflict" runs the transaction
  again, so an attempt that had committed could be applied twice. Out of
  time to check, the outcome is now unknown, and the runner repeats it
  with the key. This is the likely cause of a CI failure (seed
  1798020880277309935: counter 80, 79 commits acknowledged) that did not
  replay locally; the test now prints every attempt of a transaction that
  committed without its runner being told.
- **A transaction ended by a projection that was behind.** After a
  conflict the SDKs read again at the version they lost to, and the server
  waits up to 2 seconds for the projection to reach it. A longer stall
  (losing a consumer leader can cause one) ended the transaction with a
  503 on that read. It now costs one of the transaction's attempts
  instead. Found through a CI run in which 7 transactions committed and
  216 conflicted while writes that read the log went through: the test's
  own runner ignored the version in the conflict and kept reading the same
  stale one. The runners now follow it, and keep going after the faults
  stop, for up to 30 seconds, until enough has committed; stopping the
  projection for the whole run makes the earlier tests fail the same way.
- **A conflict that named no document.** When another write landed between
  the Data API's own check of a version and the log's, the 409 didn't say
  which document had moved. Runners read that document again at the version
  they lost to; with nothing to go by, one could read the same old version
  from a projection that was behind and lose again. A caller that tries again
  only when it knows what moved, such as the shared problems desk, gave up.
  And a batch got a 409 over a document that it had set no precondition on.
  Now the Data API reads the documents again from the leader and builds the
  write anew: it commits if its preconditions still hold, or the 409 names the
  document and its version. The fault tests count conflicts and don't look at
  what they say, so they missed it; a test of the desk with two callers at the
  same moment found it.
- **A projection held up by a lost reset.** A materializer resets its
  consumer at the start of each turn. Right after the consumer was created, a
  cluster now and then loses that request without a word (2 of 613 on three
  idle nodes), and the materializer waited for as long as its client waits for
  any answer: 5 seconds by default, and the fault tests' own 30, which
  failed a CI run before its first fault ("applied 0 of log head 2 in 30s").
  It now asks again after a second, then after two more, and so on.

## Limits

- A stream leader that the network cuts off from the other servers goes on
  believing it leads for a while. A client that still reaches it can read
  versions the other side has since replaced: in a test with the leader
  isolated, stale answers ended 9 to 19 seconds after the cut, and the
  other side had a new leader after about 5. `Log.Latest`, and with it the
  check of a transaction that only read, can be wrong in that time.
  Writes are safe, as the old leader can't commit any. Stopping, restarting
  or stepping down a leader does not open this window. The tests above do
  not partition the servers from each other.
- Nodes are shut down in order rather than crashed, so the tests do not
  cover writes lost from an unsynced page cache. JetStream's own sync
  settings govern that.
- One fault at a time, and a quorum always stays up. Losing a majority
  stops writes; it must not lose acknowledged ones, which is not yet tested.
- The harness runs in one process; network faults are modelled at the
  client connections, not between the nodes.
- Idempotency keys last two minutes (`commitlog.DedupeWindow`). A repeat
  after that is a new write. For the web SDK's offline queue that cannot
  apply a change twice: it queues only document writes with whole values
  (create, set, update with values, delete), no increments or other
  transforms, so writing one again leaves the same document. What a late
  repeat can do: a write that did land but whose answer was lost comes
  back as a 409 (its `If-Match` no longer holds) or, for `create`, "already
  exists", and the SDK reports it as failed and reads the document again,
  which shows the write. A queued `set` or `update` of a document the
  client had not cached carries no `If-Match`, so a late repeat can put
  back its value over someone else's later change. Transforms such as
  `increment` that are queued and repeated past the window would be
  applied twice; the web SDK has none, and clients that queue them (the
  Firestore SDKs' offline persistence, through the Firestore service) must
  settle within the window or treat the outcome as unknown. Keeping keys
  longer, next to the document in the projection, would close that, at the
  cost of a write per key and a sweep; not done while nothing needs it.
