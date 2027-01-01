# Importing Firebase's Storage rules

`flyerbase rules import` takes a `storage.rules` file of a Firebase project as it is. The
[Storage API](storage.md) then decides by it who may read, list, upload and delete a file.
It knows paths, methods, and [conditions](#conditions) on the caller, the names in the path, the time,
the size and type of files, `matches()`, `split()`, `size()`, `lower()` and `upper()` of a text,
`*`, `+`, `-` and `%` of numbers, a minus sign before a number, `+` of two texts, and
[`firestore.get()` and `firestore.exists()`](#documents) of a document.
**What it doesn't know yet, such as a file's own metadata, counts as no**, so the ruleset never lets in
anybody whom Firebase keeps out.

```sh
flyerbase rules import -out files/ storage.rules
flyerbase-rules -rules files/ -imported -nats nats://localhost:4222 -project demo -env dev
flyerbase-storage -firebase-ruleset files/ -rules http://localhost:8181 -project demo -env dev
```

(`flyerbase-storage` needs its [other flags](storage.md) too.) An app that has imported Firestore rules as
well serves both from one rules service: see [Documents and files together](#documents-and-files-together).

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
| 5 | untranslated | the condition counts as false, since request.resource.metadata isn't translated: request.resource.metadata.owner == request.auth.uid |
```

What isn't translated makes the whole condition a no, whatever stands around it: `!(x)` and
`true || x` are no's too. That goes for a condition that calls a function with such a part as well, and the
report names the function. If another statement covers the file, that one still counts.

## Paths

- Files are under `/b/{bucket}/o`. The bucket can be a fixed word, and the paths of nested statements add
  up. A `match` outside of `/b/{bucket}/o` lets nobody in, and the report names it.
- `{name}` is exactly one part of a file's path. A word is that word, letter case included.
- `{name=**}` is any number of parts, also none, at the end or before other parts. In a file without
  `rules_version = '2'` it is one part at least, as on Firebase.
- The whole path has to fit. The rules of an outer statement don't hold for what only an inner one covers.
- If several statements cover a file, one that allows is enough. If none does, the answer is no.

## Conditions

```text
rules_version = '2';
service firebase.storage {
  function isMember(team) {
    let teams = request.auth.token.teams;
    return request.auth != null && team in teams;
  }
  match /b/{bucket}/o {
    match /users/{owner}/{rest=**} { allow read, write: if request.auth.uid == owner; }
    match /teams/{team}/{file} { allow read: if isMember(team); }
    match /reports/{file} { allow get: if request.auth.token.role in ['editor', 'owner']; }
    match /contest/{file} { allow create: if request.time < timestamp.date(2031, 1, 1); }
    match /media/{file} { allow create: if request.resource.contentType.matches('image/.*|video/mp4'); }
    match /docs/{file} { allow create: if file.matches('[a-z0-9_-]+[.]pdf'); }
  }
}
```

A rule can limit what is uploaded, and look at the file that is there:

```text
rules_version = '2';
service firebase.storage {
  function isSmallPicture(file) {
    return file.size < 5000000 && file.contentType in ['image/png', 'image/jpeg'];
  }
  match /b/{bucket}/o {
    match /pictures/{file} {
      allow get: if resource.contentType != 'image/svg+xml';
      allow create: if resource == null && isSmallPicture(request.resource)
                    && request.resource.size < 5 * 1024 * 1024
                    && request.resource.name == 'pictures/' + file;
    }
    match /notes/{file} {
      allow write: if request.resource == null
                   || request.resource.size < 10000 && request.resource.contentType == 'text/plain';
    }
  }
}
```

| In a condition | Is |
| --- | --- |
| a name of the path, `bucket` too | the text of that part. `{rest=**}` is a path and equals no text, not even with one part |
| `request.auth` | `null` for a visitor who isn't signed in |
| `request.auth.uid` | the Firebase uid if there is one, else the account's id |
| `request.auth.token` | the claims, also nested ones such as `request.auth.token.org.name` |
| `request.time` | when the request came. `timestamp.date(2031, 1, 1)` is midnight UTC |
| `request.resource` | the file that comes in with a `create`, else `null` |
| `resource` | the file that is stored under the name, `null` if there is none |
| `resource.size` | how many bytes it has |
| `resource.contentType` | its type as it was sent, with parameters and letter case. Without one, `application/octet-stream` |
| `resource.name` | its whole path in the bucket, such as `pictures/a.png` |
| `'a'`, `5`, `4.5`, `true`, `null`, `['a', 'b']` | themselves |
| `*`, `+`, `-`, `%` | of two numbers. Whole ones stay whole, and a fraction makes a fraction. `*` and `%` come before `+` and `-`, equal ones go from left to right, and brackets go first. `%` is the remainder toward zero, so `-7 % 3` is `-1`. A whole number that doesn't fit into 64 bits, and `%` by zero, are an error |
| `-` before a number | its negative. `-` of the smallest 64-bit whole number is an error |
| `+` of two texts | the two joined, such as `'images/' + file` or `'u_' + request.auth.uid`. A name of the path, the file's name or type, and a claim can be the text |
| `==`, `!=` | for any two values. Those of two kinds differ, such as `5` and `'5'` |
| `<`, `<=`, `>`, `>=` | for two numbers, two texts or two times |
| `in` | whether a list has the value, or a map the key |
| `matches('image/.*')` | whether the whole text fits the regular expression, letter case included |
| `split('[.]')[1]` | that part of the text, split at the regular expression. A part that isn't there is a no. Empty parts at the end aren't there: `a.` has only the part `a` |
| `size()` | of a text, how many UTF-16 units it has, so an emoji is two; of a list or a map, how many entries |
| `lower()`, `upper()` | the text with its letters A to Z in small or capital form. Others, such as `É`, stay as they are |
| `&&`, `\|\|`, `!`, brackets, functions and `let` | what they are on Firebase |

- Something that is missing, such as a claim that the caller doesn't have, is an error where it is used, and so are
  `<` for two kinds and a day that doesn't exist. An error is a no, also in `!(x)`, `x != 'a'` and
  `x == null`. Only `false && x` and `true || x`, in either order, have their answer without it.
- A text with a number, `+` of `{name=**}`, a value that is missing or `null`, yes or no, a list, a map, a file
  or a time, `-` of something that isn't a number, `%` by zero, and a whole number that doesn't fit into 64 bits
  are an error too. `/` isn't translated: the report names its line, and the condition lets nobody in.
- The number in `split()[ ]` and the regular expressions can be worked out from others, such as `[2 - 1]` and
  `matches('image/' + '.*')`, but not from anything of the request or the file.
- `matches()`, `split()[i]`, `size()`, `lower()` and `upper()` of something that isn't there or is no text
  are a no too, also under `!`. `{rest=**}` is a path and no text. The content type is the one of the upload
  as it was sent, so `text/plain; charset=utf-8` isn't `text/plain`.
- `split()` at a pattern that fits the empty text at some places only, such as `split('^')` or `split('\\b')`, isn't translated.
- A pattern that can't be read makes the whole condition a no, and the report names its line. It is never
  left out, since the rule would let in more then.
- `null` has no size, type or name: to ask for one is an error too. So `allow write: if request.resource.size < 10`
  refuses each delete, since nothing comes in with it. `request.resource == null || request.resource.size < 10` allows it.
- For an upload in place of a file, `resource` is the old file and `request.resource` the new one. If somebody else takes
  a free name meanwhile, the rules are asked again, with that file.
- A copy or move is a `get` of the source, and a `create` with the source's size and type under the new name. A move is a
  `delete` of the source too. A file that was copied into the store is `null` as `resource` until it is registered.
- For a listing both are `null`, as on Firebase. So `allow read: if resource.size < 10` lists nothing.
- Other fields of a file, such as `md5Hash`, `metadata` and `timeCreated`, aren't translated, also where an argument or a
  `let` is the file. Neither is `request.method`.
- In a listing, the file's own name isn't known, as on Firebase: a condition that needs what `{file}` or `{rest=**}`
  at the end of the path stands for is a no for `list`. The names of the folders are there. Only in the path of
  [a document](#documents) is `{file}` the name of each file, so that each one is listed by its own document.
- A function sees its arguments, its `let`s, and the names and functions of the `match` statements around it, the nearest
  first. It doesn't see those of whoever calls it. A function that calls itself isn't translated.
- An agent that acts for a user has the user's uid and no claims.

## Documents

A file often belongs to a document, and who may open it stands there. `firestore.get()` reads a document of the
project's Firestore, and `firestore.exists()` says whether it is there:

```text
rules_version = '2';
service firebase.storage {
  function isMember(group) {
    let entry = firestore.get(/databases/(default)/documents/groups/$(group)/members/$(request.auth.uid));
    return entry.data.active == true;
  }
  match /b/{bucket}/o {
    match /orders/{orderId}/{file} {
      allow read: if request.auth.token.team in
        firestore.get(/databases/(default)/documents/orders/$(orderId)).data.teams;
      allow delete: if
        firestore.get(/databases/(default)/documents/orders/$(orderId)).data.status == 'draft';
    }
    match /groups/{group}/{file} { allow get: if isMember(group); }
    match /uploads/{file} {
      allow create: if firestore.exists(/databases/(default)/documents/users/$(request.auth.uid));
    }
  }
}
```

Whoever is of a team in the order's `teams` opens `orders/o1/bill.pdf`, and nobody else does. Deleting it works
while the order's `status` is `draft`.

- **The rules see each document as it was committed last**, as the [rules of documents](rules-firestore.md) do:
  the rules service reads it from the leader of the commit log for every question, not from a copy that may be
  behind. Once a change of the order is committed, the next request is decided by it, so a team that the order
  was taken from can't open its files any more. A listing asks about each file with its own document, page by page.
- The path is a document of the default database: `/databases/(default)/documents/` and then collections and
  documents in turn. Its parts are fixed words, `$(name)` of a name of the file's path, and
  `$(request.auth.uid)`, also where an argument or a `let` of a function is one of them. The names of collections
  and fields are the app's own, and documents can lie in those of others, such as `groups/$(group)/members/$(uid)`.
- Another database, a path that names a collection and not a document, and any other part, such as a claim or
  `$(orderId + 'x')`, aren't translated: the report names the line, and that `allow` lets nobody in. The other
  statements still count.
- `firestore.get(…).data` is the document's fields, also those inside of maps, such as `.data.meta.owner`.
  `firestore.get(…).id` is the last part of its path.
- Values are compared as what they are: texts, numbers, yes or no, lists and maps. A document that isn't there, a
  field that it doesn't have, and a field of another kind than the value it is compared with are an error, and so
  a no, also with `!=`: `firestore.get(p).data.mode != 'private'` is a no if `mode` is missing or `true`.
  `!firestore.exists(p)` is a yes if the document isn't there, and `x || true` stays a yes.
- A timestamp, bytes, a reference or a geopoint in a document is compared with nothing here: that part is a no. So
  the rules never let in somebody whom Firebase keeps out.
- Without a caller there is no `request.auth.uid`, so a path with it is an error, and `!firestore.exists()` of it a no.
- Copying a file asks the document of the file that it reads and of the one that it creates, and moving asks the
  one of the file that it deletes too.
- A question whose rules look nothing up reads no document. The Storage API sends the rules service what the
  condition needs, and the rules service reads the documents. **For this it needs `-imported`, `-nats`, `-project`
  and `-env`**, of the project and environment whose documents the rules read:

  ```sh
  flyerbase-rules -rules files/ -imported -nats nats://localhost:4222 -project demo -env dev
  ```

  Without them no condition that looks something up holds.
- If the commit log doesn't answer, nothing is decided: the caller gets a 503, and no decision is logged. A request
  whose rules look nothing up goes on as before.
- If the commit log answers that it has no stream for the database at all, say because nothing was ever written
  to it or `-project` or `-env` is another one, the rules service logs a warning and each part of a condition that
  looks a document up is a no, `!firestore.exists()` too. The other parts still count, so `x || true` stays a yes.

## Documents and files together

An app with a `firestore.rules` and a `storage.rules` imports each into a directory of its own, and one rules
service serves both:

```sh
flyerbase rules import -out documents/ firestore.rules
flyerbase rules import -out files/ storage.rules
flyerbase-rules -rules documents/ -imported -storage-rules files/ -nats nats://localhost:4222 -project demo -env dev
flyerbase-data -firestore-ruleset documents/ -rules http://localhost:8181 ...
flyerbase-storage -firebase-ruleset files/ -rules http://localhost:8181 -project demo -env dev ...
```

`flyerbase-data` and `flyerbase-realtime` ask it about documents and `flyerbase-storage` about files, each as
with a service of its own:

- **The two never mix.** A request of the Storage API, about a `StorageObject` and without a manifest, goes to the
  rules of `-storage-rules`; every other request, such as one of the Data API, which names the manifest of
  `documents/`, to those of `-rules`. So no rule of `storage.rules` opens a document, not even `match /{all=**}` or
  the project's workloads, and no rule of `firestore.rules` opens a file. The same names of functions, collections
  and folders in both are no problem.
- Every answer is the one that the ruleset gives when it is served alone, with the documents as they were committed
  last: a file whose rules look up an order sees the order that the Data API has just written.
- `-storage-rules` takes a directory that `flyerbase rules import` made of a `storage.rules` file. Another one, such
  as one of Firestore's rules or a ruleset written by hand, a directory that is missing or empty, and the same
  directory as `-rules` stop the start with an error that names it. It needs `-nats`, `-project` and `-env`, whose
  documents `firestore.get()` and `firestore.exists()` read. `-rules` can't have rules for files then.
- A change in either directory is taken up as for `-rules` alone, by polling or on SIGHUP, without a restart. If one
  of them can't be loaded any more, both go on as they were, and the log says which it was (`-rules` or
  `-storage-rules`, and its directory).
- `/healthz` shows one revision for both, which changes when either ruleset does, and is the same for the same two
  rulesets wherever they are mounted. Each decision, in the answer and in the [decision log](rules.md#decision-log),
  names the revision of the ruleset that made it.
- `GET /access/v1/manifest` serves the manifest of `-rules`. `-shares` adds its permits to `-rules` only.
- `-storage-rules` together with `-candidate-rules`, `-rules-bundle` or `-candidate-bundle` is an error for now.

Without `-storage-rules` the service works as before.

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

- After another import, restart `flyerbase-storage`: it reads the paths and conditions of `files/` when it starts,
  while the rules engine looks for changes by itself. Until then a statement whose path or condition is new lets nobody in.
  A ruleset imported before `*`, `+`, `-` and `%` were translated keeps its earlier conditions until it is imported again.
- `flyerbase-storage` works the conditions out, and the ruleset asks for each by a digest of its text. So
  `request.time` goes by the clock of `flyerbase-storage`. A condition with `firestore.get()` or `firestore.exists()`
  the rules service works out, with the time that `flyerbase-storage` sends it.
- `flyerbase-storage` doesn't start if `files/` has no ruleset for files, such as one of Firestore's rules.
- A file with both services is imported for Firestore, and the report names `firebase.storage` as skipped.
  Put the rules for files into a file of their own.
- `flyerbase rules ask` and `test` don't work out which statements cover a file, so ask the Storage API itself.
- Without `-firebase-ruleset`, rules that are [written by hand](storage.md#rules) decide as they did.
