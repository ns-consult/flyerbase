# Use files with the emulator

`flyerbase-emulator` has documents, but no files. To try an upload, the rules for files or a function that runs after an upload, you need a cluster, or a store and two more services on your computer.

The emulator now serves the Storage API at its own address, under `/v1/buckets/`, with the answers and errors of `flyerbase-storage`. Nothing else has to run.

- Uploading, downloading, a part of a file, a file's own name for the download, listing, copying, renaming and deleting work from the web SDK, the Go SDK and `flyerbase storage`.
- A signed address leads to the emulator itself. It opens that one file without a token until its time is over, and then gives a 403, as a changed one does.
- The ruleset that the emulator was started with decides. If it has none of the actions for files, nobody may do anything with them.
- An upload and a delete send the same events as on the cluster. `flyerbase-dispatcher`, started beside the emulator, hands them to a function.
- With `-data`, files are kept in that directory and are there after a restart, with their type and generation. Without it they are gone when the emulator stops.

No name of a file leads out of that directory, and an upload that breaks off leaves the file from before as it was. Files can be as large as in `flyerbase-storage`, 32 MiB.

The docs have the whole way as commands: start the emulator, put a file, list it and open it.

This is the first part of [#1239](https://github.com/ns-consult/flyerbase/issues/1239). It builds on `try-your-task-queues-on-your-computer`, which changes the emulator too, and on `upload-only-if-the-name-is-free`, which the emulator's own store has to do as well.
