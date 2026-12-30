# Import rules that choose between two values

Rules often have a helper that returns one of two values, such as somebody's roles or an empty list:

```text
function roles() {
  return request.auth != null && request.auth.token.roles != null ? request.auth.token.roles : [];
}
allow read: if 'editor' in roles();
```

`flyerbase rules import` drops every rule that calls it. `condition ? a : b` is now translated where `a` and `b` are values: texts, numbers, yes or no, lists, maps and documents, from the rule, a claim, a document or a parameter of a function.

The result can be compared, used with `in`, `hasAny`, `hasAll` and `hasOnly`, and calculated with. A field can be read from it, as in `(exists(p) ? get(p).data : resource.data).owner`. It can go through further functions, and one choice can stand inside another.

Only the side that the condition picks counts. If the other one reads a claim that nobody has, that doesn't matter. If the picked one can't be read, the rule says no, for `==`, for `!=` and with `!` before it. The same goes for a condition that can't be decided, for example because it reads a missing claim.

If the two sides are of different kinds, each request gets Firestore's answer for the side that is picked. A use whose meaning can't be kept is reported with its line and isn't counted as translated. A list query whose rule needs a choice by the stored document gives only documents that the rule allows, or is refused.

If this is made in parts, the first part is a choice between two texts or two lists, with `==`, `!=`, `in` and `hasAny`. That is of use by itself.

This is [#1176](https://github.com/ns-consult/flyerbase/issues/1176). It builds on `compare-whole-lists-and-maps-in-imported-rules`, which changes the same files.
