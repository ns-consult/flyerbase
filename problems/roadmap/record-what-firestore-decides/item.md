# Record what Firestore decides

To compare imported rules with the old ones, you need Firestore's own answers. Its emulator has them, but asking it case by case is a program that everybody writes again.

`flyerbase rules record -cases cases.jsonl -out answers.jsonl firestore.rules` does it. A case is a line of JSON: `{"id": "owner-edits", "auth": {"uid": "alice", "claims": {"team": "red"}}, "documents": {"posts/p1": {"owner": "alice"}}, "writes": [{"update": "posts/p1", "data": {"title": "Hi"}}]}`. Instead of `writes` it can have `"get": "posts/p1"`. A write is a `create`, a `set`, an `update` or a `delete`, and all writes of a case go in one commit. Without `auth` it asks as a guest.

The emulator's address is in `-emulator` or `FIRESTORE_EMULATOR_HOST`. The command gives it the rules file, and for every case it empties its own project, puts the `documents` there past the rules, and then asks as the case's user, over REST. It uses a project name of its own that begins with `demo-`, so it touches nothing else in the emulator. An address that isn't this machine is refused, since only an emulator takes such sign-ins.

For each case it writes a line in the same order: `{"id": "owner-edits", "allowed": true, "at": "2026-12-28T15:00:00Z"}`. Only a refusal by the rules is `false`. Reading a document that isn't there is allowed if the rules let it through. Anything else, such as an update of a missing document, is `{"id": …, "error": …}`, never a no.

Rules that the emulator doesn't take end the command with the emulator's message. If it stops in the middle, the file from before stays as it was. An id that is there twice, or a line that isn't a case, is an error with its line before anything is sent.

This is from [#1033](https://github.com/ns-consult/flyerbase/issues/1033).
