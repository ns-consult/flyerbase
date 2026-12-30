# See how far one change got

An order was paid and the mail never came. `flyerbase functions status` says how each function does as a whole, but not whether it ever got this one change. To find out, somebody has to compare sequence numbers in NATS by hand.

`flyerbase functions reached orders/o1` takes the newest change of that document, or with `-version N` another one, and says for each function that listens to it how far it is:

```console
$ flyerbase functions reached orders/o1 -project demo -env dev
orders/o1  version 4712  updated  2027-01-03T08:00:00Z
fn-mail    failed    4713-9c1e  retries-exhausted  status 503  5 attempts
fn-search  waiting
fn-stock   finished
```

- `waiting`: not given to it yet. `finished`: it is done with it, or had nothing to do because its `events` or `fields` leave the change out. `failed`: it is on the list of failed events, with the same id and words as in `functions failed`. `sent again`: it failed and was sent once more.
- NATS doesn't say which of several events under way is done. For those the word is `given`: it has it, and may still be working on it.
- `newer`: the function began to listen only after the change, so it never gets it.
- Functions that listen to other documents, files, schedules or queues aren't listed. If none listens, it says so and that is no error.
- A deleted document works too. A document or version that the log doesn't have is an error that names it.
- `-json` prints an object with `path`, `version`, `change`, `time` and `functions`, each with `name`, `state` and, if it failed, `id`, `reason`, `status` and `attempts`.
- `-database` and `-shards` are as for `flyerbase data history`.

It only reads: no event is taken, delayed or sent, and nothing that is in the document is printed. The other commands stay as they are.

This is part of [#1333](https://github.com/ns-consult/flyerbase/issues/1333).
