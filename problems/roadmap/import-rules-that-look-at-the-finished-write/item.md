# Import rules that look at the finished write

With `getAfter` and `existsAfter` a Firestore rule looks at a document as it will be once the whole batch is written: an order may be created only together with its receipt. `flyerbase rules import` can't translate them today, so it drops the rule.

The import now translates both, for the same paths as `get` and `exists`. The Data API gives the rules the finished state of every document that the request writes, for a single write, a batch and a transaction. It works that out before it asks about the first write, so their order doesn't matter. A field that an update doesn't name keeps its value, and the server's own changes, such as adding to a number, are done.

The answers are Firestore's. Order and receipt together are allowed. The order alone isn't, unless the right receipt was there before. A receipt for another order, or one that the same batch deletes, is a no. A rule can look at its own document too. If a document won't be there, a comparison with one of its fields fails, for `!=` as well.

A document that the request doesn't write is seen as `get` sees it. `get` and `exists` still see everything as it was before, also in the same rule. If one write is refused, nothing of the batch is written and no event comes out.

Uses that can't be translated are reported with their line and count as false. Rulesets that were imported before work as they did.

This is from [#1037](https://github.com/ns-consult/flyerbase/issues/1037).
