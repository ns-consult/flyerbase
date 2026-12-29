# Run a Firebase function as it is

A function written with `onDocumentCreated` from `firebase-functions` runs on Flyerbase today only after a rewrite. Hand it a Flyerbase event, and it finds no document, does nothing and reports no error.

The Firebase bridge kit now has a program that runs it without a change: `node dist/src/run-function-main.js ./app/index.js sendNotification`. It listens on `$PORT` and hands the function that the app's module exports under that name each event that the dispatcher sends.

- Functions made with `onDocumentCreated`, `onDocumentUpdated`, `onDocumentDeleted` and `onDocumentWritten` of `firebase-functions/v2/firestore` get `event.params`, `event.id`, `event.time`, and `event.data` with the old and the new document. Timestamps, references, bytes and points are what they are on Firebase.
- Functions made with `onSchedule` run when a schedule fires.

It answers 2xx once the function is done, and 500 if it throws or its promise fails, so that the event is tried again. The error is in the log. An event of another kind, or for a document that the function's path doesn't fit, gets a 400 that says why, and the function isn't called.

If the module can't be loaded, doesn't export that name, or exports a kind of function that isn't in this list, the program stops at the start with a message that names it. The function keeps its own version of `firebase-functions`.

If this is made in parts, the first part is the program with `onDocumentCreated` alone, from its start to its answers. That is of use by itself. The other three kinds for documents come next, and `onSchedule` last.
