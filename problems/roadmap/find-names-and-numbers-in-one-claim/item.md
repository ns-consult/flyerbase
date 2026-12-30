# Find names and numbers in one claim

An app that shortens its permissions from names to numbers has both in its tokens for a while, and its rules ask for both: `allow read: if 'orders:view' in request.auth.token.permissions || 7 in request.auth.token.permissions;`. `flyerbase rules import` drops the rule with "Long in a list of String".

Rules can now look for texts and whole numbers in one list, with `in`, `hasAny`, `hasAll` and `hasOnly`, also with both in one question: `hasAny(['orders:view', 7])`. That goes for a claim, a field of the document as it is and as it would be, and a field of a document that `get()` reads.

- The list may have texts, numbers, both, or something else beside them, and may be empty. What the rule doesn't ask for doesn't matter to `in`, `hasAny` and `hasAll`; `hasOnly` says no because of it.
- `7` and `'7'` are two different things.
- `in` also finds a name among the keys of a map, as in Firestore.
- If the claim is missing, or is of another kind, only what reads it fails: another part of the rule after `||` can still allow the request, and so can another rule.

A list in the rule with anything but texts and whole numbers in it is translated or reported as today.

This is the second part of [#1178](https://github.com/ns-consult/flyerbase/issues/1178). It builds on `check-what-is-inside-a-map-in-imported-rules`, which changes the same files.
