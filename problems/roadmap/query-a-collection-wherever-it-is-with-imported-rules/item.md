# Query a collection wherever it is, with imported rules

Firestore's collection group query reads all collections of one name, such as every session's `feedback`. With imported rules, Flyerbase refuses each one: "no rules cover collection group feedback".

Such a query now works where Firestore's own rules allow it: by a match with a leading wildcard, `match /{path=**}/feedback/{id}`. If its rule is `allow list: if resource.data.userId == request.auth.uid`, a user gets their own feedback out of all sessions, and nobody else's. That goes for queries, counts and sums, and listeners.

A match on one place only, such as `match /sessions/{s}/feedback/{id}`, doesn't open a collection group query. In Firestore it doesn't either. If no match with a leading wildcard is there, the answer stays as it is today.

What the rules don't let the caller list never comes back. A rule that can't be turned into a filter makes the query fail, or leaves its documents out, as with other queries. For a workload nothing is held back.
