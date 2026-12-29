# Compare a server timestamp with the rules' time

`allow create: if request.resource.data.createdAt == request.time;` is how an app makes sure that a time is the server's: only a write with `serverTimestamp()` gets through. `flyerbase rules import` counts the rule as translated, but Flyerbase refuses nearly every such write, because the document gets its time from one clock and the rule from another a moment later.

With imported rules, `request.time` is now the time that the write's server timestamps get. So a create, a set or an update with `serverTimestamp()` passes the rule every time, also if the rules service runs elsewhere, answers slowly or has a clock that is off. All writes of a batch or a transaction have one time, and the document that is stored has the time that the rules saw.

A time that the client chose itself doesn't equal `request.time`, unless it hits the same millisecond, which is as fine as the rules compare. `<`, `>` and durations added to `request.time` work as before, and in a read it is the time of the request. No request to the Data API can choose the rules' time, and `context.now` in rules that weren't imported stays the rules service's own clock.

A case for `flyerbase rules record` and `flyerbase rules replay` can now have such a write: `{"create": "posts/p1", "data": {"title": "Hi"}, "serverTimestamps": ["createdAt"]}`. The names are whole names of top-level fields. `record` sends them to Firestore's emulator as server timestamps, and `replay` gives them the time in the answer's `at`, which is also its `request.time`. A name that is also in `data`, or `serverTimestamps` on a `delete`, is an error with its line.

This is [#1186](https://github.com/ns-consult/flyerbase/issues/1186). It builds on `count-only-the-fields-that-changed-in-imported-rules`, which changes the same files.
