# Upload files with Firebase's own SDK

With `-firebase-buckets`, an app on Firebase's web SDK can open files that are in Flyerbase. It can't upload any: `uploadBytes` and `uploadString` get a 404.

`POST /v0/b/{bucket}/o?name=…` with `X-Goog-Upload-Protocol: multipart` takes them now. The body is `multipart/related` with two parts, first the metadata as JSON and then the file, as the SDK sends it. The answer is 200 with the metadata that `GET` has for this file, with a `downloadTokens`.

- The content type is the one in the metadata, else that of the second part, else `application/octet-stream`.
- The rules are asked for `writeObject` with the file's real size, its type and its name, and the event is the one of a native upload. Refused is a 403, and nothing is stored.
- An upload over a file is allowed or not as in the native API. Links to the old file stop working.
- `name` in the address counts. If the metadata names another one, that is a 400.
- A file over `-max-size` is a 413, and the service never holds a whole large file in memory. A body that ends early, has another number of parts, or has metadata that isn't JSON is a 400, and nothing is stored.
- A line in the file that looks like the boundary, but isn't, belongs to the file. Every byte arrives as it was, and an empty file works.
- `metadata` (the SDK's `customMetadata`), `cacheControl`, `contentDisposition`, `contentEncoding` and `contentLanguage` can't be kept yet. An upload with one of them that isn't empty is a 400 that names it, rather than losing it silently.

The native API stays as it is. The guide's list of the SDK's calls is brought up to date.

This is part of [#1202](https://github.com/ns-consult/flyerbase/issues/1202). It builds on `open-files-with-firebases-own-sdk`, which changes the same files.
