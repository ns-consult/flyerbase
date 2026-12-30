# Open files with Firebase's own SDK

An app on Firebase's web SDK can keep its code for documents and change only the host. For files it has to be rewritten: `getDownloadURL`, `getMetadata`, `getBytes`, `list` and `deleteObject` speak a protocol that Flyerbase doesn't.

`flyerbase-storage -firebase-buckets shop.appspot.com=uploads` serves that protocol for the bucket `uploads`, under `/v0/b/shop.appspot.com/o`:

| Request | Answers |
|---|---|
| `GET /v0/b/{bucket}/o/{name}` | the file's metadata: `name`, `bucket`, `size` (a text), `contentType`, `md5Hash`, `timeCreated`, `updated`, `generation`, `metageneration`, `downloadTokens` |
| the same with `?alt=media` | the file itself, or a part of it for a `Range` |
| `DELETE` on it | 204 |
| `GET /v0/b/{bucket}/o?prefix=a/&delimiter=/&maxResults=…&pageToken=…` | `prefixes`, `items` with `name` and `bucket`, and `nextPageToken` if there is more |

`{name}` is one part, with `%2F` for its slashes. The caller's token comes as `Authorization: Firebase TOKEN` or `Bearer TOKEN`. The rules decide as for the native API, and a delete is the same event.

- Whoever may read a file gets a `downloadTokens`, with which `getDownloadURL` makes a link. `?alt=media&token=…` opens this file for anybody until it is deleted or uploaded anew, as on Firebase, and no other. It works on every replica and after a restart. A wrong token counts as none.
- Errors are `{"error": {"code": 404, "message": "…"}}` with 400, 401, 403 or 404. A bucket that isn't in the flag is a 404. A `prefix` that is neither empty nor ends in a slash is a 400, and so is changing metadata, with a message that it isn't possible yet.
- Pages at the addresses in `-cors-origins` may send the headers that the SDK sends.
- A file that is opened here can't run as a page of this host: it is sent with `nosniff` and `Content-Security-Policy: sandbox`.

Without the flag these addresses stay a 404. The storage guide lists which of the SDK's calls work and how a page sets the host.

This is part of [#1202](https://github.com/ns-consult/flyerbase/issues/1202). It builds on `name-the-parts-of-a-files-path-in-rules`, which changes the same files.
