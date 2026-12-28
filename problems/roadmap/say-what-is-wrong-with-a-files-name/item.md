# Say what is wrong with a file's name

A file's name can have 1,024 bytes. But many stores also have a limit for each part between two slashes, often 255. Upload a file with a longer part, and the Storage API answers `500 internal error`. Nobody can tell from it that a shorter name would do, and an app tries again for nothing.

If the store refuses a name because it is too long (S3's error `KeyTooLongError`), the answer is now 400, and its error has the name and says that the store doesn't take one that long. That goes for an upload, for the new name of a copy or a rename, and for registering a file that was copied into the store.

Nothing has changed then: no file, no event, and with a rename the old file is still there. The store's own message, its address and the name of its bucket aren't in the answer.

The API doesn't set a limit of its own for a part, since other stores take longer ones: there, such a name works as it does today. Other errors of the store stay as they are, also other 400s, and so do the checks that a name has to pass before the store is asked.

`flyerbase storage put` prints the reason and ends with an error. The docs name the limit beside the other rules for names.
