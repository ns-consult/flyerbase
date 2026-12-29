# Start your functions' triggers on your computer

What wakes a function is in its `Function` file: the documents, the bucket, the queue or the schedule, and how often a failed event is tried again. On a cluster that becomes the dispatcher's list of triggers. To try the function on your computer you have to write that list by hand, with names of streams and subjects.

`flyerbase functions triggers -url thumbnails=http://127.0.0.1:9000 functions/ > triggers.json` now writes it from the same files. `flyerbase-dispatcher -config triggers.json` then sends the events to the program at that address.

- It reads the `Function` files that are named, and those that end in `.yaml` or `.yml` in a directory that is named, also below it. A file can have several parts. What isn't a `Function` is passed over.
- `-url NAME=URL` can be there several times. Each trigger is exactly the one that the cluster would get for the function, with its name, filter, types, fields, tries, waits, order and limits, but with this address.
- `-project` and `-env` are as in the other commands of `flyerbase functions`, whatever namespace the file names.
- A function without a `-url` isn't in the list, and one without a trigger can't be. The command says so on standard error for each, and goes on.
- The list is sorted by name, so the same files always give the same bytes.

Nothing is written, and the command ends with an error that names the file and the function, if a trigger isn't valid, two functions have one name, a `-url` names no function or isn't an `http` or `https` address, or a file can't be read as YAML.

A function gets only what happens after its trigger is there. The docs have the whole way as commands, with `flyerbase-emulator`, the dispatcher and a function.

This is the first part of [#1236](https://github.com/ns-consult/flyerbase/issues/1236).
