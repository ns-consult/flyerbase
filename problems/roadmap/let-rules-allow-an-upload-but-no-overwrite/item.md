# Let rules allow an upload but no overwrite

Signed papers and evidence should be written once. In Firebase the rules say it: `allow create: if request.auth != null; allow update: if false;`. In Flyerbase an upload asks the rules for `writeObject`, whether the name is free or not, so whoever may upload a file may also replace it.

With `writeObject` the rules now get `context.replaces`: true if a file has the name already, and false if the upload makes a new one. This allows only new files:

```cedar
permit (principal is User, action == Action::"writeObject", resource in Folder::"evidence")
when { context has replaces && !context.replaces };
```

An upload that such a rule refuses gets 403, and the stored file stays as it is. Of several uploads of one new name at the same moment, at most one is decided with `replaces` false and stored. For the others it is true.

Copying and renaming tell it about the new name in the same way. For registering a file that was copied into the store, also with `flyerbase storage import -rules`, it is false as long as the file isn't registered. If the store can't say whether a file is there, the upload fails and the rules aren't asked.

A ruleset whose schema doesn't have `replaces` decides as before, also when two uploads come at the same moment. Downloads, listings and deletes don't get it. The docs show how Firebase's `create`, `update` and `write` are written with it.

This is the first half of [#1198](https://github.com/ns-consult/flyerbase/issues/1198). It builds on `upload-only-if-the-name-is-free`, which changes the same files.
