# Check a file's name and kind in imported rules

Most Storage rules look at what kind of file somebody uploads, and many at its name: `request.resource.contentType.matches('image/.*|video/mp4')`, `file.matches('[a-z0-9_-]+[.]pdf')`. The import of Storage rules reports both as not translated, so those uploads are refused.

It translates `matches()` now, on a named part of the path, on `name` and `contentType` of `request.resource` and `resource`, on the uid and on claims, with every pattern that Firebase takes. It decides as Firebase does:

- The whole text has to fit. `image/png` doesn't fit `'image'`, `video/mp4x` doesn't fit `'image/.*|video/mp4'`, and `a.pdfx` doesn't fit the pattern above.
- Large and small letters differ: `IMAGE/PNG` doesn't fit `'image/.*'`.
- The content type is the one of the upload as it was sent, so `text/plain; charset=utf-8` isn't `text/plain`.
- `{rest=**}` is a path and no text, so `rest.matches('a/.*')` is a no.
- On something that isn't there or is no text the rule says no, also under `!`.

So are `split()` with an index, as in `file.split('[.]')[1] == 'pdf'`, `size()` of a text, `lower()` and `upper()`, on the same texts. `size()` counts as Firestore's does, so an emoji is two. An index that isn't there makes that part of the rule a no, also under `!`.

A pattern that can't be read makes the condition `false`, and the report names its line. It is never left out, since the rule would let in more then. Firestore's rules are imported as before.

This is part of [#1200](https://github.com/ns-consult/flyerbase/issues/1200). It builds on `import-firebases-storage-rules`, which changes the same files.
