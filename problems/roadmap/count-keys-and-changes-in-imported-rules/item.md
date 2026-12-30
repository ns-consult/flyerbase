# Count keys and changes in imported rules

Rules limit how many fields a document has, `request.resource.data.keys().size() <= 5`, and how many a change touches, `request.resource.data.diff(resource.data).affectedKeys().size() == 1`. `flyerbase rules import` drops both with "Cedar cannot count a list's elements". Only whether there are any at all works, such as `affectedKeys().size() == 0`.

It translates them now:

- `keys().size()` and `size()` of a whole document: the stored one, the new one, and one that `get()` reads. For a map in it, and a map claim, they work as today.
- `size()` of `affectedKeys()`, `addedKeys()`, `removedKeys()`, `changedKeys()` and `unchangedKeys()`, for every `diff()` that the import translates.
- Each can be compared with a whole number, or with another size, with `==`, `!=`, `<`, `<=`, `>` and `>=`, on either side.

The new document counts as it is after the write: a field that the write leaves alone counts, and one that it deletes doesn't. A field with `null` counts, and what Flyerbase keeps beside a document for itself never does. A write that changes nothing has 0 affected keys. `keys()` of something that isn't a map, or is missing, is an error that lets nobody in, also with `!` before the comparison.

A list query under such a rule gives only documents that the rule allows, or is refused.

This is part of [#1183](https://github.com/ns-consult/flyerbase/issues/1183). It builds on `see-what-changed-inside-a-map-in-imported-rules`, which changes the same files.
