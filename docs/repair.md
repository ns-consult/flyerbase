# Repairing a bad function revision

A canary catches a bad revision, but by then it has written some documents.
`flyerbase replay` shows what a revision would write; `flyerbase repair`
finds what a bad revision *did* write and corrects it.

## How it finds the writes

Every event a function writes through the Data API (and the tasks, messaging
and storage APIs) carries `functionrevision`, the Knative revision of the pod
that wrote it. The revision comes from the function's workload token, which the
Auth API fills in from the pod named in the service account token
([auth-api.md](auth-api.md#function-revisions)), not from anything the function
sends. Turn it on with `flyerbase-auth -function-revisions`.

## What it does

1. Reads the database's commit log (every shard, from `-from-seq` or
   `-from-time`) and picks the document events whose `functionrevision` is the
   bad revision (and, with `-function`, whose `authid` is the workload).
2. Follows each one's `causationid` to the event that triggered it, in the
   log or in `-cause-streams` (such as the storage stream), and sends that
   event to the fixed revision as a [dry run](functions.md#dry-run).
3. For each document the bad revision wrote, starts from the document as it
   was before the bad revision's first write (the event's `old`), applies the
   fixed revision's writes, and compares the result with what the bad
   revision left (`new` of its last write), values and their
   [types](data-api.md#batches-and-transactions) alike. A document that differs gets a
   correction: a `PUT` of the whole document, or a `DELETE` if the fixed
   revision would not have created it. A document the fixed revision writes
   but the bad one missed gets a correction on top of its last version.
   An event has types only for the document as it is after it, so for a slice that
   begins with the bad write the change before it is looked up in the log.
4. With `-apply`, sends each correction to the Data API with `If-Match` on
   the version the bad revision left, as caused by the bad event
   (`Ce-Causationid`, same correlation). The log stays append-only: the bad
   writes and their corrections are both there, linked, so a repair is
   auditable.

## What it leaves for a human

- **Documents changed since.** If anyone else wrote the document after the
  bad revision did, it is reported instead of corrected. If someone writes it
  between the plan and the apply, `If-Match` fails and it is reported as a
  conflict.
- **Causes it cannot replay:** the causing event is not in the slice or the
  given streams, or the fixed revision's dry run failed.
- **Documents whose types are unknown:** the log no longer has the change before the
  bad write ([compaction](archive.md#compaction)), the document held texts or places then, and the
  fixed revision doesn't write it whole. A correction could turn a time into a plain text.
- **Side effects outside the database.** Events the bad revision caused that
  are not document writes (message sends, tasks) are listed. Calls the
  function made itself (webhooks, mail, payments) are not in the log at all:
  check those by hand.

The exit status is 3 when any of these is left.

## Example

```sh
flyerbase repair -project demo -env dev -revision publisher-00007 -function publisher \
  -fixed http://candidate-publisher.fb-demo-dev.svc -from-time 2026-12-22T09:00:00Z
# prints the plan; nothing is written

FLYERBASE_TOKEN=$OPERATOR_TOKEN flyerbase repair ... -apply -data http://flyerbase-data.fb-demo-dev.svc
```

## Limits

- The fixed revision's dry run reads the database as it is now, not as it
  was when the cause first happened. A function whose writes depend on other
  documents can answer differently today; review the plan before `-apply`.
- Corrections are whole-document `PUT`s, so they also undo fields the bad
  revision's write set that the fixed revision does not touch.
- Writes the bad revision made through a transaction are corrected one
  document at a time.
