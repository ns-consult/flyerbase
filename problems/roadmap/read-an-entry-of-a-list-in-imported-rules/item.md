# Read an entry of a list in imported rules

A rule can look at one entry of a list: `resource.data.owners[0] == request.auth.uid`, or the last one with `tags[tags.size() - 1]`. `flyerbase rules import` drops each such rule with "index with a computed key", so what it allowed is refused.

It translates them now, with Firestore's answers. The place is a whole number written in the rule, or the size of the same list minus one.

- The list can be in the stored or the new document at any depth, in a claim, or in a document that `get()` reads.
- The entry can be compared, looked for with `in`, and checked with `is`. If it is a map, its fields and `keys()` can be read: `items[0].price > 0`, `items[0].keys().hasOnly(['price', 'name'])`.
- A place past the end or below zero, an empty list, and a field that is missing, `null` or a map make that part of the rule an error. It lets nobody in, also with `!=` or with `!` before it.
- `tags.size() < 2 || tags[1] == 'x'` is yes for a short list, since the second half isn't needed.
- For a text, `name[0]` is its first character, as in Firestore.

A place that comes from a field or a claim, and a key of a map that is put together or cut out, such as `roles['u_' + request.auth.uid]`, stay in the report as not translated. So does an entry of an entry's list.

A list query under such a rule gives only documents that the rule allows, or is refused. The parts of `split()` work as today.

This is part of [#1188](https://github.com/ns-consult/flyerbase/issues/1188). It builds on `find-a-key-of-a-map-in-imported-rules`, which changes the same files. A test in `role_lookup_test.go` still asks that `tags[0]` is dropped, and changes with this.
