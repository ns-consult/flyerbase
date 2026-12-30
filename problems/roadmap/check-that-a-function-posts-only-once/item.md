# Check that a function posts only once

A function gets an event, posts a payment to a ledger, and stops before it has answered. The event comes again, as it should, and the payment is posted twice. Ledgers prevent that with an `Idempotency-Key`: a second posting with the same key isn't entered. But nothing checks that a function sends the same key again, and this only shows when something breaks.

`flyerbase functions conformance -outside 127.0.0.1:9099 http://localhost:8081/` plays that ledger. You start your function with this address as the one it posts to. After the checks that are there today come two more, `posts-once` and `dry-run-posts-nothing`:

1. It delivers an event. At the first posting it breaks the delivery off, as a crash would, and only then takes the posting.
2. It delivers the same event twice more, each time to the end.
3. It delivers another event as a dry run.

`posts-once` fails, and says at which posting and why, if

- a `POST`, `PUT`, `PATCH` or `DELETE` came without an `Idempotency-Key`,
- the same key came with another method, address or body,
- the same posting (method, address and body) came under more keys than within a single delivery, or
- the last delivery brought a key that wasn't there before.

It is fine to send nothing the second time. If nothing was posted at all, that is a failure that says so. Any other method is answered and doesn't count. `dry-run-posts-nothing` fails if the dry run posted.

`-event FILE` sends the event in that file, in CloudEvents' JSON, for a function that does nothing with the usual one. Each step gets an id that wasn't used before, but for the deliveries of step 1 and 2, which share one. The ledger answers 201 with `{}`. An address that is taken, a file that can't be read or isn't an event, and `-event` without `-outside` are errors before anything is sent.

Without `-outside`, the command, its output and its exit code stay as they are. The functions guide says what the key should be made of: the event's id, and which posting of that event it is.

This is part of [#1335](https://github.com/ns-consult/flyerbase/issues/1335).
