# Run a function only when a field changes

A function on a document runs on every write to it. One that sends a mail when an order's `status` changes is also started, and paid for, when somebody edits a note in the same order, and has to find out for itself that nothing matters.

`trigger.document` of a `Function` now takes `fields: [status, address.city]`, and a trigger in `triggers.json` the same `fields`. The function then gets an update only if one of these fields is different after it. Values are compared as they are stored, with their types: the same text written again is no change, and a field that comes or goes is one. A map counts as changed if anything in it is.

A document that is created runs it if it has one of the fields, and one that is deleted if it had one. One that is erased always runs it, since that event doesn't say what was in it. What `events` leaves out stays out. An event that the function doesn't get counts as done: it isn't tried again and isn't on the list of failed events. The order and the limits of the others stay as they are.

Without `fields`, or with an empty list, everything is as today. A field name that isn't valid is refused, and so are `fields` with a storage, schedule, queue or flag trigger, each with a message that says what is wrong.
