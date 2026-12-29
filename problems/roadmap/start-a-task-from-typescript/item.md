# Give work to a task queue from TypeScript

The Go SDK can put a task into a queue. A server or a function in Node, and a page in the browser, have to write that request themselves.

`await db.enqueue("thumbnails", { id: "photo-42", data: { photo: "photos/42.jpg" } })` of `@flyerbase/web` now does it, in the browser and in Node. The answer has the task's `id`, `at` as a `Date`, which is when it is due, `duplicate`, which is true if a task with this id was there already, and `pending`, which says of such a task whether it is still to be done. A duplicate adds nothing.

- The id is optional.
- A task can wait until a time with `at`, a `Date`, or for a while with `delaySeconds`.
- Both together, a delay below zero or that isn't a whole number, a time more than 30 days ahead, a date that isn't one, an empty name of a queue and a task without `data` are errors before anything is sent. `data: null` is data.
- A queue's name with characters such as `/` or `..` never reaches another address.
- What the rules or the API refuse arrives as a `FlyerbaseError` with its status.

The SDK doesn't send a task a second time by itself when an answer gets lost, and nothing is kept for later when the client is offline. The README says that an id makes it safe for the app to try again.

This is part of [#1159](https://github.com/ns-consult/flyerbase/issues/1159). It builds on `stay-signed-in-from-the-browser`, which changes the same package.
