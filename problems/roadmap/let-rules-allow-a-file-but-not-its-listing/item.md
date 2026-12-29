# Let rules allow a file but not its listing

Whoever knows the name of a shared photo may open it, but nobody should get a list of all photos. In Firebase the rules say `allow get: if true; allow list: if false;`. In Flyerbase a listing asks the rules the same question as a download, `readObject`, so a file that can be opened can also be found.

With `readObject` the rules now get `context.listing`: true if the question comes from a listing, and false if somebody wants that one file. This allows only the download:

```cedar
permit (principal, action == Action::"readObject", resource in Folder::"shared")
when { context has listing && !context.listing };
```

Such a file isn't in a listing, and its folder doesn't show because of it. The page has no hint that something was left out. A rule can also allow the listing alone. Then the file's name, size and type are in the listing, and opening it is a 403.

Every way to get one file is a download: the redirect, the signed address with `alt=url`, a part of a file, and the old name when a file is copied or renamed. `flyerbase storage get -recursive` can save only what it finds, so the docs say that it needs both.

A ruleset whose schema doesn't have `listing` decides as before. Uploads and deletes don't get it. The docs show how Firebase's `read`, `get` and `list` are written with it.

This is the second half of [#1198](https://github.com/ns-consult/flyerbase/issues/1198). It builds on `let-rules-allow-an-upload-but-no-overwrite`, which changes the same files.
