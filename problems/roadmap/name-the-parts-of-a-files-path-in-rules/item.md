# Name the parts of a file's path in rules

Firebase's Storage rules give names to parts of a path: `match /tenants/{tenantId}/members/{memberId}/{file}` with `request.auth.token.tenantId == tenantId` keeps one customer's files from another. Rules in Flyerbase see only the whole path as one text, and can't compare a part of it with a claim.

`flyerbase-storage -paths '/tenants/{tenantId}/members/{memberId}/{file},/public/{rest=**}'` now names them. For every question about a file, the rules get the parts in `context.params`, and the bucket's name in `context.bucket`:

```cedar
permit (principal is User, action == Action::"readObject", resource in Folder::"tenants")
when {
  context.params has tenantId && principal.token has tenantId &&
  context.params.tenantId == principal.token.tenantId
};
```

- A path has to fit from its beginning to its end. `/tenants/{tenantId}/members/{memberId}/{file}` doesn't fit `tenants/t1/members/m1/x/a.pdf`, so nothing is named there.
- `{rest=**}` stands for all that is left, also for nothing, and can only be the last part. It is the text with its slashes.
- If several paths of the flag fit, all their names are there. A name that would have two values is left out, so that a rule that needs it says no.
- Uploads, downloads, listings, deletes, copies, new names and registering get them alike. A listing gets them for each file.

A path that isn't one, a name that is twice in one path or `**` in the middle stops the program at the start with a message that names it. `flyerbase storage import -rules` takes the same `-paths`. Without the flag `context.params` is empty. A ruleset whose schema has neither `params` nor `bucket` decides as before, and `owner` and `-owner-folders` work as they do today.

This is [#1197](https://github.com/ns-consult/flyerbase/issues/1197). It builds on `let-rules-allow-a-file-but-not-its-listing`, which changes the same files.
