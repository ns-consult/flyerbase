# Run a Firebase function when a file changes

Many Firebase functions begin when a file was uploaded: they make a small picture or read a table. Such a function, made with `onObjectFinalized`, has to be rewritten before it runs on Flyerbase.

The program of the Firebase bridge kit that runs a Firebase function as it is, `node dist/src/run-function-main.js ./app/index.js makeThumbnail`, now also takes functions made with `onObjectFinalized` and `onObjectDeleted` of `firebase-functions/v2/storage`.

The function gets the event that the dispatcher sends for an upload or a delete:

- `event.bucket`, `event.id` and `event.time`, and `event.type` as on Firebase, such as `google.cloud.storage.object.v1.finalized`.
- `event.data` with `bucket`, `name`, `size` as a number, `contentType`, `md5Hash` and `timeCreated`, which is the event's time if the event names no other. `generation` is Flyerbase's own, a text. What Flyerbase doesn't know, such as `metadata`, is missing.
- The bucket's name is Flyerbase's. A bucket in the function's options isn't compared with it, because the trigger says which files count, and the docs say so.

As with documents, the answer is 2xx once the function is done, and 500 if it throws or its promise fails, so that the event is tried again. An event of another kind gets a 400 that says why, and the function isn't called: an upload doesn't start an `onObjectDeleted`.

`onObjectArchived` and `onObjectMetadataUpdated` stop the program at the start with a message, since Flyerbase has no such events. The docs show a trigger for a folder, and say that the function still reads the file itself from wherever its own code looks.

This is part of [#1223](https://github.com/ns-consult/flyerbase/issues/1223). It builds on `call-a-firebase-function-from-your-app`, which changes the same program.
