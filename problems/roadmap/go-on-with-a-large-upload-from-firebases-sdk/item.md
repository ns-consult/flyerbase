# Go on with a large upload from Firebase's SDK

`uploadBytesResumable` sends a file that is larger than 256 KiB in pieces, so that people see how far it is, can pause it, and go on after a lost connection. Flyerbase takes only uploads in one go from Firebase's SDK.

Now it takes the pieces too, on the addresses of `-firebase-buckets`:

1. `POST /v0/b/{bucket}/o?name=…` with `X-Goog-Upload-Protocol: resumable`, `X-Goog-Upload-Command: start`, `X-Goog-Upload-Header-Content-Length` and the metadata as JSON is answered with `X-Goog-Upload-URL` and `X-Goog-Upload-Status: active`.
2. A `POST` to that address with the command `upload` and `X-Goog-Upload-Offset` adds a piece. `upload, finalize` adds the last one, and its answer is the file's metadata with `X-Goog-Upload-Status: final`.
3. The command `query` answers with `X-Goog-Upload-Size-Received`, from where the SDK goes on. `cancel` ends the upload, and what has arrived is deleted.

- The rules are asked at the start, with the size and type that were announced, and once more at the end. Until then nobody sees a new file, and an old one with that name stays as it was. The event comes at the end.
- A piece at another offset than what has arrived is a 400 that changes nothing. So is a last piece that doesn't make up the announced size. More than `-max-size` is a 413 at the start.
- If the answer to the last piece was lost, `query` says `final`, and sending that piece again gives the same file without a second event.
- The next piece may reach another replica, or the same one after a restart.
- Only who began an upload can go on with it. For anybody else the address is a 403.
- What was left unfinished for a day is deleted, and never shows in a listing.

A page at an address in `-cors-origins` can read these headers. Uploads in one go stay as they are.

This is part of [#1202](https://github.com/ns-consult/flyerbase/issues/1202). It builds on `upload-files-with-firebases-own-sdk`, which changes the same files.
