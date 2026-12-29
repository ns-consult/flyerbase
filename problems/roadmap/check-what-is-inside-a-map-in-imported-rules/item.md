# Check what is inside a map in imported rules

Rules that check what is written look into maps too: `request.resource.data.address.keys().hasOnly(['street', 'city'])` and `request.resource.data.address.street.size() <= 100`. `flyerbase rules import` does both only for the document's own fields. Inside a map it drops the rule, so nobody can write there any more.

`keys()` and `size()` now work on a field at any depth of the document, as it is and as it would be, on claims, and on the fields of a document that `get()` reads. `keys()` of such a whole document works too. They can be compared as at the top: `keys()` with `hasOnly`, `hasAll`, `hasAny` and `in`, `size()` with a number and `==`, `!=`, `<`, `<=`, `>`, `>=`.

- `size()` is a text's length, a list's or a map's number of entries, and counts a text as it does for a top-level field.
- If the field is missing, or something on the way isn't a map, the rule says no, also with `!` before it. So does `size()` of a number, a boolean or `null`, and `keys()` of anything that isn't a map.
- Whether a field is a text, a list or a map is only known when the request comes, also in a document that `get()` reads. `get(…).data.tags.size()` counts the entries if `tags` is a list there. Today such a request ends with a 400.
- `keys().hasOnly(…)` is true for an empty map, and for one that has only some of the names.
- A function that gets the map as its parameter, such as `function okAddress(a) { return a.keys().hasOnly(['street', 'city']); }`, works the same.

`diff()` inside a map is dropped and reported as today.

This is part of [#1183](https://github.com/ns-consult/flyerbase/issues/1183) and [#1184](https://github.com/ns-consult/flyerbase/issues/1184). It builds on `give-a-missing-value-a-default-in-imported-rules`, which changes the same files.
