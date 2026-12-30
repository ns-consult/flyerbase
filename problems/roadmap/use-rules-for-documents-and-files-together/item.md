# Use imported rules for documents and files together

A Firebase app has `firestore.rules` and `storage.rules`. Each can be imported, but the rules service serves one ruleset, so an app with both would need two rules services.

`flyerbase-rules -rules documents/ -imported -storage-rules files/` serves both. `flyerbase-data` and `flyerbase-realtime` ask it about documents and `flyerbase-storage` about files, each as with a service of its own.

- The two never mix. A rule of `storage.rules` can't open a document, not even `match /{all=**}`, and none of `firestore.rules` can open a file. The same names of functions, collections and folders in both are no problem.
- The answer to every question is the one that the ruleset gives when it is served alone.
- `-storage-rules` takes a directory that `flyerbase rules import` made from Storage rules. Another one, or one that is the same as `-rules`, stops the start with an error that names it.
- A change in either directory is taken up as today, without a restart. If one of them can't be loaded any more, both go on as they were, and the log says which it was.
- The service's revision changes when either ruleset does, and the decision log tells which revision decided.
- `-storage-rules` together with `-candidate-rules` or a bundle is an error for now.

Without the flag the service works as before.

This is part of [#1200](https://github.com/ns-consult/flyerbase/issues/1200). It builds on `look-up-a-document-in-storage-rules`.
