# Compare your imported rules with Firestore

Whoever moves from Firestore wants to know that the imported rules decide as the old ones did. How much was translated doesn't say that. Answers do.

`flyerbase rules replay -cases cases.jsonl -firestore answers.jsonl rules/` asks the imported rules about each case and compares with what Firestore said. A case is a line of JSON: `{"id": "owner-edits", "auth": {"uid": "alice", "claims": {"team": "red"}}, "documents": {"posts/p1": {"owner": "alice"}}, "writes": [{"update": "posts/p1", "data": {"title": "Hi"}}]}`. `documents` is what is there before. Instead of `writes`, a case can `"get": "posts/p1"`. A write is a `create`, a `set` (the whole document), an `update` (these fields) or a `delete`, and all of a case count together: one no is a no. Without `auth` it is a guest. Requests are shaped as the Data API does it.

An answer is `{"id": "owner-edits", "allowed": true, "at": "2026-12-28T15:00:00Z"}`, and the rules see that time as now.

It prints a line for each case that doesn't agree, by its id: `now yes`, `now no`, `no answer` if Firestore's is missing or has an `error`, and `can't ask` with the reason, such as a path that isn't a document's. A document that no rule covers is a no, as in both products. Then it counts them all. Only two equal answers count as agreeing.

With `-strict` it ends with an error unless all agree. A case with `"known": "why"` may differ: it is printed as known and is no error, but a missing answer still is. An id that is there twice, or a line that isn't a case, is an error with its line. `-json` prints the same for a program. No output has a claim or a field's value.

This is from [#1033](https://github.com/ns-consult/flyerbase/issues/1033).
