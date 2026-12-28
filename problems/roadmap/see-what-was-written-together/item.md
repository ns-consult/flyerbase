# See what was written together

A batch or transaction changes several documents at once, and each change is an event of its own. Whoever gets one of them learns the transaction's id and how many events it has, but not which documents. If a trigger passes on only some of them, nobody knows what is missing.

`GET /v1/transactions?path=items/a&version=42` on the Data API answers with the commit that wrote this version of this document: `{"transactionId": "…", "size": 3, "complete": true, "writes": [{"path": "items/a", "version": 42, "eventId": "…", "type": "…"}]}`. The writes are in the order of the log, deletes too. A write that changed nothing has no event, so it isn't there and doesn't count. For a write on its own the id is empty, the size is 1, and it is the only one listed.

If the log no longer has some of the events, `complete` is false and the others are listed. A version that the log doesn't have, or that belongs to another document, is a 404 with an error in JSON, and a path or version that can't be one is a 400. It never lists a write of another commit.

Only those who may list collections may ask: operators, workloads and admins. Others get a 403. It answers from the log and shows no document's fields.

An agent written in Go that gets an event over HTTP loses the transaction's id and size today. It gets both now, and an event with a size that isn't a number is refused.

This is from [#1041](https://github.com/ns-consult/flyerbase/issues/1041).
