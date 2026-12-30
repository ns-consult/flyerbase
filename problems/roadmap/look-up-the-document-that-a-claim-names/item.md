# Look up the document that a claim names

An app with many customers has the customer's id in a claim, and its rules ask for that customer's document: `allow read: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId));`. `flyerbase rules import` drops the rule, since a path in `get()` and `exists()` can have only the caller's id, names from the path and top-level fields of the document.

A part of such a path can now also be a claim, a claim inside another as in `request.auth.token.job.id`, a field inside a map of the document, and `get('tenantId', 'none')` on the claims or the document.

- If the claim or the field is missing, the rule says no, also with `!exists(…)`.
- If it is there but can't be a document's name, such as a number, `null`, an empty text or a text with a `/`, nothing is there: `exists()` is false, `!exists()` is true, and a rule that reads a field of `get()` says no. A `/` in a claim never leads to a document further down.
- Several rules that ask for the same document read it once for each request.

A part that comes from another looked-up document, or is worked out, is dropped and reported as today. So is `getAfter()` with one of the new parts.

This is part of [#1187](https://github.com/ns-consult/flyerbase/issues/1187). It builds on `look-up-somebodys-role-in-imported-rules`, which changes the same files.
