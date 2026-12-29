# Upload a file only if its name is free

An upload replaces the file that has its name. If two people save `report.pdf` at the same moment, or a program tries again after somebody else was faster, a file is gone and nobody hears of it.

An upload with the header `If-None-Match: *` now only makes a new file. If one has the name already, the answer is 412 with a message that says so. The stored file stays as it is, and no event is sent. Of several such uploads of one name at the same moment, one gets 201 and the others 412, and there is one event.

- Copying and renaming (`?copyFrom=`) take the same header for the new name. After a 412 the old file is still there.
- A file that was copied into the store and isn't registered yet counts as one that is there.
- The rules are asked first. Whoever may not upload there gets 403, whether the name is free or not.
- If the store's answer to an upload gets lost and the service sends the file again, its own file doesn't turn into a 412.
- `If-None-Match` with anything but `*` is a 400 on these requests, and without the header everything stays as it is.

The service hands the header on to the store (`If-None-Match: *` on S3's `PutObject` and `CopyObject`), so that the store decides who was first. It also looks by itself before that, for stores that don't know the header. The docs say that there, two uploads at the same moment can still both go through.

In the terminal, `flyerbase storage put -new uploads report.pdf ./report.pdf` does it. If the name is taken, it says so and fails.

This is the first part of [#1204](https://github.com/ns-consult/flyerbase/issues/1204).
