# Importing Firebase's Storage rules

`flyerbase rules import` takes a `storage.rules` file of a Firebase project as it is. The
[Storage API](storage.md) then decides by it who may read, list, upload and delete a file.
**So far it knows paths, methods and the conditions `true` and `false`. Every other condition
counts as no**, so the ruleset never lets in anybody whom Firebase keeps out.

```sh
flyerbase rules import -out files/ storage.rules
flyerbase-rules -rules files/ -imported -nats nats://localhost:4222 -project demo -env dev
flyerbase-storage -firebase-ruleset files/ -rules http://localhost:8181 -project demo -env dev
```

(`flyerbase-storage` needs its [other flags](storage.md) too.) The rules engine serves one ruleset,
so an app that has imported Firestore rules as well runs a second one for its files.

```text
rules_version = '2';
service firebase.storage {
  match /b/{bucket}/o {
    match /public/{rest=**} { allow read; }
    match /inbox/{file} { allow create: if true; }
  }
}
```

With these rules everybody may read `public/2026/menu.pdf` and upload `inbox/new.txt`. All else is refused.

## The report

It is the one of [Firestore's rules](rules-firestore.md), also with `-json`: how many `allow` statements there
are, how many are translated and dropped, and the line of each condition that isn't translated. The import
goes on after a condition that it can't even read. `-min-coverage 90` fails if fewer than 90%
are translated.

```console
$ flyerbase rules import -out files/ storage.rules
## storage.rules

2 allow statements: 1 translated, 0 partial, 1 dropped (coverage 50%).

| Line | Kind | Detail |
|---|---|---|
| 5 | untranslated | the condition counts as false, since only true and false are translated: request.auth != null |
```

What isn't translated makes the whole condition a no, whatever stands around it: `!(x)` and
`true || x` are no's too. If another statement covers the file, that one still counts.

## Paths

- Files are under `/b/{bucket}/o`. The bucket can be a fixed word, and the paths of nested statements add
  up. A `match` outside of `/b/{bucket}/o` lets nobody in, and the report names it.
- `{name}` is exactly one part of a file's path. A word is that word, letter case included.
- `{name=**}` is any number of parts, also none, at the end or before other parts. In a file without
  `rules_version = '2'` it is one part at least, as on Firebase.
- The whole path has to fit. The rules of an outer statement don't hold for what only an inner one covers.
- If several statements cover a file, one that allows is enough. If none does, the answer is no.

## Methods

| Firebase | Allows here |
| --- | --- |
| `get` | reading one file, asking for its address, and being the source of a copy or move |
| `list` | seeing the file in a listing, but only in a file with `rules_version = '2'` |
| `create` | an upload, also in place of a file that is there; registering a file that the store has; being the target of a copy or move |
| `delete` | deleting a file, and being the source of a move |
| `update` | nothing: it is for changes of a file's metadata, which this API doesn't have yet |
| `read`, `write` | `get` and `list`; `create`, `update` and `delete` |

Without `rules_version = '2'`, also with `'1'`, Firebase refuses every listing, whatever the rules say. So does the
import: `list`, and the `list` in `read`, lets nobody in, and the report names the line. `get` stays as it is. An app that
lists files needs version 2, there as here.

An `allow` without a condition is one with `if true`. It also holds for a visitor who isn't signed in.

The project's workloads may do everything, as Firebase's server SDKs do. With `-no-workloads` the rules hold for
them as for anybody else.

## Good to know

- After another import, restart `flyerbase-storage`: it reads the paths of `files/` when it starts, while
  the rules engine looks for changes by itself. Until then a statement whose path is new lets nobody in.
- `flyerbase-storage` doesn't start if `files/` has no ruleset for files, such as one of Firestore's rules.
- A file with both services is imported for Firestore, and the report names `firebase.storage` as skipped.
  Put the rules for files into a file of their own.
- `flyerbase rules ask` and `test` don't work out which statements cover a file, so ask the Storage API itself.
- Without `-firebase-ruleset`, rules that are [written by hand](storage.md#rules) decide as they did.
