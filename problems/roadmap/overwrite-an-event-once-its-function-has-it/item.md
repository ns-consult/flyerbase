# Leave no copy of a failed event once its function has it

An event that a function failed on is kept with its content, which can be about a person. `flyerbase functions forget` overwrites it on the server's disk. But if you send it again with `flyerbase functions resend` and the function takes it, the event is only crossed out. Its content stays in the files of the stream for a time that nobody can tell, and since it is off the list, `forget` can't reach it any more.

Once the function has answered 2xx, the event's content is now overwritten in the stream, as `forget` does it. That goes for events of documents, schedules and task queues, for one sent again by its id and for all of a function's, and for a stream with several copies.

An event that the function refuses again stays on the list with its content, as today, and can be sent again or forgotten.

If the dispatcher stops between the function's answer and the overwriting, the next one finishes it. As today, the function can get the event a second time then, with the same id. An event that is gone already is no error and holds nothing up.

The list, the commands and what the function gets stay as they are. Events that were sent again before this change aren't looked for, and the docs say so, and that the document or task the event came from stays where it is.
