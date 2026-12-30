# Find a key of a map in imported rules

Many apps keep a project's members in a map, `members: {"alice": "owner"}`, and let them in with `request.auth.uid in resource.data.members`. Firestore looks for the key there. `flyerbase rules import` takes the field for a list, so everybody is refused, alice too, while the report says that the rule was translated. If the same rule reads `members[request.auth.uid]` as well, it is dropped.

`x in field` now has Firestore's answer for whatever the field holds when the request comes:

- For a list, it is yes if `x` is in it, as today.
- For a map, it is yes if `x` is one of its keys, whatever its value is, also `null`. A number, yes or no, and `null` are never a key: `0 in {"0": 1}` is no.
- A missing field, a text, a number, yes or no, and `null` make that part of the rule an error. It lets nobody in, also with `!` before it.

The field can be in the stored or the new document at any depth, in a claim, or in a document that `get()` reads. `x` can be `request.auth.uid`, a claim, a name from the path, a field or a text. A key with a dot, a quote or a `/` in it is one key. `x in field` works beside `field[x]` and `field.keys()` in one rule.

A list query under such a rule gives only documents that the rule allows, or is refused. Rules that were imported earlier go on as they are until they are imported again.

This is [#1408](https://github.com/ns-consult/flyerbase/issues/1408). It builds on `tell-a-time-from-a-text-in-imported-rules`, which changes the same files.
