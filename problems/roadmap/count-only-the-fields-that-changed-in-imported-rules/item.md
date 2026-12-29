# Count only the fields that changed in imported rules

A form saves the whole document again, though somebody only changed the title. The rule `!request.resource.data.diff(resource.data).affectedKeys().hasAny(['owner'])` allows that in Firestore, since the owner is the same as before. With imported rules, Flyerbase takes every field that the write names for a changed one and refuses it. Where a rule wants a field to change, it allows too much.

`affectedKeys()` now has exactly the top-level fields whose value differs between the stored and the new document, however the write is made: as a set, a merged set or an update, alone, in a batch or in a transaction.

- A field that is added or removed counts, and so does one that becomes null.
- A field that a server timestamp, an increment or another transform changes counts.
- A change anywhere inside a map or a list counts for its top-level field. The order of a list matters, the order of a map's keys doesn't.
- 1 and 1.0 are the same value.

`addedKeys()`, `removedKeys()`, `changedKeys()` and `unchangedKeys()` are now translated as well. `changedKeys()` has only the fields that both documents have, with different values. All five work in whatever is translated for `affectedKeys()` today, so also with `size() == 0`. The import no longer notes that `changedKeys()` is read as `affectedKeys()`.

`flyerbase rules replay` gives the same answers as the Data API. Rules that weren't imported still get the fields that the write names in `context.updateMask`, and rules imported before keep their answers until they are imported again.

This is [#1185](https://github.com/ns-consult/flyerbase/issues/1185). It builds on `let-people-in-whose-claim-has-another-form`, which changes the same files.
