# Look up a document in Storage rules

A file often belongs to a document, and who may open it stands there:

```text
match /orders/{orderId}/{file} {
  allow read: if request.auth.token.team in
    firestore.get(/databases/(default)/documents/orders/$(orderId)).data.teams;
  allow delete: if
    firestore.get(/databases/(default)/documents/orders/$(orderId)).data.status == 'draft';
}
```

The import of Storage rules leaves such rules out, so nobody gets in. It translates `firestore.get()` and `firestore.exists()` now, with paths made of fixed words, named parts of the file's path and the caller's uid, also through functions and `let`.

- With the rules above, somebody of a team in the order's `teams` opens `orders/o1/a.pdf`, and somebody of another team doesn't. Deleting works while `status` is `draft`, and not from the moment it changes.
- The rules see the document as it was committed last, as for documents. If the log doesn't answer, nothing is decided and the caller gets a 503.
- A missing document, a missing field and a field of another kind make that part of the rule a no, also with `!=`. `!firestore.exists(…)` is a yes for a missing document. `||` with something that is true still allows.
- In a listing, each file is asked about with its own document.
- A question whose rules look nothing up reads no document.
- A path to another database than `(default)`, or one that is made of something else, is reported with its line and says no.

The guide says how fresh the document is, and that the rules service needs `-nats`, `-project` and `-env` for this.

This is part of [#1199](https://github.com/ns-consult/flyerbase/issues/1199) and [#1200](https://github.com/ns-consult/flyerbase/issues/1200). It builds on `check-a-files-name-and-kind-in-imported-rules`, which changes the same files.
