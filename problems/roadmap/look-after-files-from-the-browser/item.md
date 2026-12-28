# Look after files from the browser

A web app keeps its documents with the web SDK, but not its files. To upload a picture that somebody picked, it has to write the requests itself.

`db.bucket("uploads").object("users/alice/cat.jpg").upload(file)` puts a `File`, a `Blob` or bytes into a bucket as they are, with the file's own type, and `upload(file, {contentType: "image/webp"})` with another. Without any type it is `application/octet-stream`. `url()` on the same object gives `{url, expiresAt}`, the link that the Storage API hands out for 15 minutes, for a picture or a download. `delete()` deletes the file. An upload and a delete answer with the file's name, size and type.

`db.bucket("uploads").listAll("users/alice")` gives `{files, folders}`, all that is in a folder. `list("users/alice", {pageSize, pageToken})` gives one page, with a `nextPageToken` if there are more, so an app can go on later from where it stopped. A page that comes back short or empty before the end isn't taken for the end. If a page can't be read, `listAll` fails, and never gives a shortened list that looks complete.

The calls go to the client's `url`, signed in as its other calls are, so the rules decide. Names with spaces, umlauts, a question mark or a percent sign work, and a slash parts folders. An empty name is an error before anything is sent.

If the rules say no, a file isn't there or it is too large, the app gets a `FlyerbaseError` with the status, also when the answer isn't JSON. Files aren't kept for offline use, and a call that fails isn't tried again by itself. Everything else in the SDK stays as it is, and its README has an example.
