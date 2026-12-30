# Go from one document to the next in imported rules

Rules often find a document through another one. The person's document names the organisation, and the organisation's document says whether they may read:

`get(/databases/$(database)/documents/orgs/$(get(/databases/$(database)/documents/users/$(request.auth.uid)).data.org)).data.open == true`

`flyerbase rules import` drops that, and paths whose last part is put together from texts and fields. It now translates three more kinds of path, in `get()` and `exists()`, also when a function or a `let` holds a part of it:

- **From a document that was looked up:** a part of the path is a field of it, at any depth. A chain can have up to five documents. A longer one stays in the report as not translated.
- **Put together:** `$(request.auth.uid + '_' + resource.data.team)`, with up to eight texts, `request.auth.uid`, claims, parts of the path, and fields of the stored or the new document.
- **`getAfter()` and `existsAfter()` with a claim** in the path. They see the other writes of the same batch, as they do for other paths.

The answers are Firestore's:

- If a document on the way or its field is missing, or the field is a list or a map, that part of the rule is an error. It lets nobody in, also with `!exists(…)`.
- If the field is `null`, a number, yes or no, an empty text, or a text with `/`, nothing is there: `exists()` is no, and `!exists()` is yes.
- A path that is put together from something that isn't a text is an error. If the result is empty or has a `/`, nothing is there.
- No text in a document or a claim can lead to a document of another collection.

A list query under such a rule gives only documents that the rule allows, or is refused.

This is part of [#1187](https://github.com/ns-consult/flyerbase/issues/1187). It builds on `count-keys-and-changes-in-imported-rules`, which changes the same files.
