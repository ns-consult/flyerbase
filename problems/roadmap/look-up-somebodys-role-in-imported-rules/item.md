# Look up somebody's role in imported rules

Firebase's own guide keeps roles in a map in the document, with the people's ids as keys: `allow update: if resource.data.roles[request.auth.uid] == 'editor';`. `flyerbase rules import` drops each rule that does so, with "index with a computed key", and every request that needs it is refused.

The import now translates a map's value whose key is only known when the request comes, in the document as it is and as it would be, in a claim, and in a document that `get()` reads. The key can be `request.auth.uid`, a claim, a name from the path or a text field of the document. `roles.get(request.auth.uid, '')` works with such a key too.

The value can be compared with `==`, `!=` and `in`, tested with `is`, and a field can be read from it, as in `resource.data.members[request.auth.uid].level >= 2`.

- If the key isn't in the map, or `roles` is missing, a list or a text, the rule says no. That is so for `==`, for `!=` and with `!` before it.
- If the key is there with a value of another kind, such as a number or `null`, `== 'editor'` is false and `!= 'editor'` is true.
- A key is one name, also if it has a dot in it: `a.b` isn't the field `b` in `a`.

`list[0]`, a key that is worked out and an index in an index are dropped and reported as today. A list query whose rule needs such a value gives only documents that the rule allows, or is refused.

This is part of [#1188](https://github.com/ns-consult/flyerbase/issues/1188). It builds on `import-rules-that-choose-between-two-values`, which changes the same files.
