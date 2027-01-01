# Storage API

Uploads and downloads of files, authorized by the same rules as documents,
with an event on the log for every upload. Code in
[`internal/storage`](../internal/storage), served by
[`cmd/flyerbase-storage`](../cmd/flyerbase-storage), routed at the edge under
`/v1/buckets/` ([edge](edge.md)). The object store is SeaweedFS locally and
Cloud Storage on GKE ([ADR-0007](adr/0007-object-store.md)).

## Endpoints

| Call | Does |
|---|---|
| `PUT /v1/buckets/{bucket}/objects/{name}` | Upload. `Content-Length` and `Content-Type` are required. Returns 201 with size, content type, `md5Hash`, the event id and its sequence. |
| `GET /v1/buckets/{bucket}/objects/{name}` | 307 to a signed URL valid for 15 minutes. |
| `GET /v1/buckets/{bucket}/objects/{name}?alt=url` | The signed URL and its expiry as JSON. |
| `GET /v1/buckets` | `{"buckets": [...]}`, those of the first 100 in which you may download a file. A bucket is there as long as it has a file. |
| `GET /v1/buckets/{bucket}/objects?folder={name}` | What is in a folder, in pages. See [Listing a folder](#listing-a-folder). |
| `DELETE /v1/buckets/{bucket}/objects/{name}` | Delete. Returns 200 with what the object was, the event id and its sequence. |
| `POST /v1/buckets/{bucket}/objects/{name}` | Register an object that was copied into the store directly. Returns 201 when it was registered now, 200 when it was known already. See [Registering copied objects](#registering-copied-objects). |
| `POST /v1/buckets/{bucket}/objects/{name}?copyFrom={old}` | Copy a file inside the store, or rename it with `&move=true`. Returns 201 with what an upload returns. See [Copying and renaming](#copying-and-renaming). |

| Status | When |
|---|---|
| 400 | Bad object name (empty segment, `.` or `..`, control characters, over 1024 bytes), bad bucket name, missing `Content-Length`, or a body shorter than it |
| 400 | Listing: a bad folder name, page size or page token |
| 401 | The bearer token is invalid |
| 403 | The rules deny it. Reading a missing object you could not read anyway is also 403, so existence does not leak |
| 404 | The object does not exist and you may read that path |
| 413 | Over the hard cap (`-max-size`, 32 MiB by default), checked before the rules |
| 507 | There is no room left, where the files are [in NATS](#without-a-bucket) |

## Listing a folder

```http
GET /v1/buckets/uploads/objects?folder=users/alice&pageSize=2
```

```json
{"files": [{"name": "users/alice/cv.pdf", "size": 90112, "contentType": "application/pdf"}],
 "folders": ["users/alice/flyers"],
 "nextPageToken": "V2Xk..."}
```

`files` are the files directly in the folder and `folders` the folders in it,
all by their full names. Both are always there, `[]` when they are empty.

| Parameter | Means |
|---|---|
| `folder` | The folder's name, with or without a slash at its end. Without it, or empty, it is the bucket itself. |
| `pageSize` | How many files and folders a page has together: 1 to 1000, 100 by default. It can change from page to page. |
| `pageToken` | The `nextPageToken` of the page before. It is good for the same folder of the same bucket alone. |

The last page alone has no `nextPageToken`, so go on until there is none. A page before
it is full, unless looking for files that you may read took too long (see below): then it has
fewer than you asked for, or none. Going through all pages gives each file and folder once, also
when others come or go meanwhile. Each page shows what is there when it is
asked for.

**You see what you may read.** A file is listed if the rules allow
`readObject` on it with `context.listing` true (see [Rules](#rules)), and a folder if
there is such a file anywhere below it. The answer is the same as if the others
weren't there, but for a page that ends early: it doesn't say that something was left out, and a folder that
isn't there looks like one with nothing for you in it, which is an empty list
and no error. Objects that were copied into the store with a name that the API
doesn't take, such as one that ends in a slash, are left out as well.

Each file that you may not read still costs a look at the object and a
question to the rules, so a page takes longer where many of them come before
what you may read. A folder that shows isn't read any further.

After 5 seconds (`flyerbase-storage -list-time`) a page ends with what it has, so
that no request goes through a large bucket on its own. Its `nextPageToken` goes on
from there. Such a page says that there are files that you may not read, or that the
store was slow, but not which: the token is encrypted. The key comes from the store's
secret key, so when that changes, a listing under way gets a 400 and has to begin
again.

## Reading files with Firebase's web SDK

An app that has Firebase's SDK can read, list, upload and delete files with it as before. Say which of its buckets is
which one here. Several pairs have commas between them:

```sh
flyerbase-storage -firebase-buckets shop.appspot.com=uploads -cors-origins https://app.example.com
```

In the app only the host changes, once, before the first call:

```js
import { getStorage, ref, getMetadata, getBytes } from "firebase/storage";

const storage = getStorage(app); // its storageBucket is still shop.appspot.com
storage.host = "files.example.com"; // in TypeScript: (storage as any).host

const file = ref(storage, "flyers/jazz.png");
const { size, contentType } = await getMetadata(file);
const bytes = await getBytes(file);
```

The SDK then calls `https://files.example.com/v0/b/shop.appspot.com/o/flyers%2Fjazz.png`. For a server without
TLS on your computer, use `connectStorageEmulator(storage, "localhost", 8080)`. A proxy in front of
the service has to pass on `/v0/b/` with the `%2F` as it is; the chart's edge routes only
`/v1/buckets/` so far.

| The SDK's call | Here |
|---|---|
| `getMetadata` | Works. `generation` is the id of the upload's event, and `timeCreated` is the same as `updated`. |
| `getBytes`, `getBlob`, `getStream` | Work, also with a limit. Others can ask for one `Range` of bytes. |
| `getDownloadURL` | Works. The link opens the file for anyone: see [Sharing a file by a link](#sharing-a-file-by-a-link). |
| `list`, `listAll` | Work: the files of a folder that the caller may see, and the folders with such a file. A page has up to 1000 of both together, also without `maxResults`. |
| `deleteObject` | Works, with the same event as a `DELETE` of the API above. |
| `uploadBytes`, `uploadString` | Work. The answer is the file's metadata, with a `downloadTokens`. |
| `uploadBytesResumable` | Works, across replicas and restarts, with progress, pause, resume, and cancel. Unfinished uploads expire after a day. |
| `updateMetadata` | Not yet. |

- The rules decide as for the API above: `readObject` for reading, with `context.listing` false, and for each file of a
  listing, with it true; `writeObject` for an upload, with the file's real size and type; `deleteObject` for a delete. A listing leaves out what the caller may not see. The SDK sends
  its token as `Authorization: Firebase TOKEN`; `Bearer TOKEN` is as good. Whose tokens are taken is what
  `-issuer` and the `-firebase-…` flags say. Without a token the caller is a visitor.
- The bytes come from this service and not from a signed address. They are sent with `nosniff` and
  `Content-Security-Policy: sandbox`, so a file that is opened in a tab can't run as a page of this host.
- Errors look like Firebase's, `{"error": {"code": 404, "message": "…"}}`: 400 for a bad name, a body that isn't the
  SDK's upload, a wrong offset or final size, metadata over 64 KB, or something that isn't supported yet, 401 for a bad token, 403 if the rules say no, 404 for
  a file that isn't there or a bucket that isn't in the flag, 413 if the file is over `-max-size`. The letter case of
  the bucket's name counts. No answer names the bucket behind it.
- An upload waits in a temporary file until all of it is there, up to `-max-size` for each upload that is under way.
  That goes for a visitor too whom the rules then refuse, since they may look at the file's size.
  The file is in `$TMPDIR`, or `/tmp`, and is gone afterwards. A container with a read-only file system needs a place
  for it, or each upload is a 500:

  ```yaml
  containers:
    - name: storage
      volumeMounts:
        - {name: tmp, mountPath: /tmp}
  volumes:
    - name: tmp
      emptyDir: {sizeLimit: 1Gi}
  ```

- Without the flag these addresses are a 404.

### Sharing a file by a link

Whoever may read a file can share it with Firebase's `getDownloadURL`:

```js
const link = await getDownloadURL(ref(storage, "flyers/jazz.png"));
```

The link opens this one file for anyone who has it, without signing in and without a question to the
rules, on every replica and after a restart. It can't be used to change anything or to read the metadata.

It stops working when the file is replaced or deleted: by a new upload, also of the same bytes, by a copy or a
rename over it, or because the file itself is renamed. After that the rules decide again for whoever uses
it, and the file that is there by then has a new link. A change of the rules doesn't end a link, so to take
one back, upload the file anew.

The token in a link is worked out from the file and the store's secret key, and is kept nowhere. When that
key changes, all links end. A file that was copied into the store gets its link too; [registering
it](#registering-copied-objects) for the first time ends that one.

## Only if the name is free

`If-None-Match: *` on an upload, a copy or a rename makes only a new file: 412 if one has
the name (`flyerbase storage put -new`). On a store that doesn't know the header, two uploads
at the same moment can still both go through.

## Rules for new files and for overwrites

When the rules are asked for `writeObject`, `context.replaces` says whether a file has the name
already: `false` for a new file, `true` for an overwrite. This is how Firebase's rules are written:

| Firebase | Cedar |
| --- | --- |
| `allow create` | no condition: on Firebase an upload is a `create`, also over a file that is there |
| `allow create: if resource == null` | `when { context has replaces && !context.replaces }` |
| `allow update` | nothing: it is about a file's metadata alone, which can't be changed here yet |
| `allow write` | no condition, and `deleteObject` for `delete` |

```cedar
@id("new-files-only")
permit (principal is User, action == Action::"writeObject", resource is StorageObject)
when { context has replaces && !context.replaces };
```

The schema has to declare it, or the rules don't get it and decide as before:

```cedar
action "writeObject" appliesTo {
  principal: [User],
  resource: [StorageObject],
  context: { "replaces"?: Bool },
};
```

- For a copy or a rename it is about the new name.
- If several uploads want one free name at the same moment, one of them makes the file. The
  others are asked about once more, with `true`.
- Registering a file that was copied into the store directly counts as new until the file
  is registered.
- If the store can't say whether there is a file, the write fails and the rules aren't asked.
- Reading, listing and deleting don't have it.

## Copying and renaming

A file can get another name without being downloaded and uploaded again. Both names are in the
same bucket:

```http
POST /v1/buckets/uploads/objects/users/alice/new.png?copyFrom=users/alice/old.png&move=true
```

- Without `move=true` the old file stays. With it, it is deleted once the new one is there.
- The content type stays that of the old file. A file that has the new name already is
  replaced, as by an upload.
- The rules are asked for `readObject` on the old file, `writeObject` on the new one with its
  real size and type, and for a move `deleteObject` on the old one, before anything is copied.
- Functions get the same events as for an upload and a delete.
- If the delete of a move fails, the answer is an error that says that both files are there.

## From a terminal

```sh
$ flyerbase storage list uploads flyers
flyers/2026/
flyers/jazz.png  48213  image/png
$ flyerbase storage get uploads flyers/jazz.png
jazz.png  48213 bytes
$ flyerbase storage put uploads flyers/fair.txt ./fair.txt
flyers/fair.txt  19  text/plain
$ flyerbase storage delete uploads flyers/fair.txt
flyers/fair.txt  deleted
```

These go through the Storage API, so the rules decide as they do for an app.
`-url`, or `FLYERBASE_STORAGE_URL`, is its address, `http://localhost:8080` by
default. Your token is in the file that `-token-file` names, or in
`FLYERBASE_TOKEN`, as for [`flyerbase data`](data-api.md#from-a-terminal). It
goes to that address and never to the store.

A token is good for a quarter of an hour. To stay signed in, give the file with your
refresh token instead, and the address of the [Auth API](auth-api.md) in `-auth-url` or
in `FLYERBASE_AUTH_URL`:

```sh
flyerbase storage list uploads -auth-url https://auth.example.com -refresh-token-file refresh.txt
```

Each command gets its token itself then, and `list` gets the next one if it takes
longer than its token is good. If the Auth API gives a new refresh token, the file has it
before the command goes on: it is replaced as a whole, and only you can read it then. The
refresh token goes to the Auth API and nowhere else, and errors have neither token in
them. If there is no next token, `list` ends with an error after what it has shown.
`-refresh-token-file` doesn't go together with `-token-file`, and it counts more than
`FLYERBASE_TOKEN`.

- `flyerbase storage list BUCKET [FOLDER]` prints the folders, with a slash at
  their end, and the files with their size in bytes and their type, all by their
  full names, with a tab between them. Characters that a terminal would act on are printed as escapes,
  such as `\u001b`.
- `flyerbase storage get BUCKET NAME [FILE]` saves a file under the last part of
  its name, or as `FILE`, or in it if that is a directory. A file that is there
  already stays, unless you give `-overwrite`. The name is taken only once the
  download is whole, so a broken one leaves nothing behind.
- `flyerbase storage get BUCKET FOLDER [DIRECTORY] -recursive` saves all files of a
  folder and of the folders in it. See [Saving a folder](#saving-a-folder).
- `flyerbase storage put BUCKET NAME FILE` uploads a file, in place of one that
  has the name. `-type` sets its type. Without it, the ending of `NAME` decides, or
  else that of `FILE`, or it is `application/octet-stream`.
- `flyerbase storage delete BUCKET NAME` deletes one file, never a folder.

### Saving a folder

```sh
$ flyerbase storage get uploads flyers backup -recursive
backup/jazz.png  48213 bytes
backup/fair.txt  there already
flyers/2026/a.png  not saved: backup/2026/a.png is there already. With -overwrite the new file takes its place
1 saved (48213 bytes), 1 there already, 1 not saved
```

`flyers/2026/a.png` goes to `backup/2026/a.png`. Without `DIRECTORY` the files go to one that
is called like the folder, or like the bucket if the folder is `/`, which is the whole
bucket. You get what you may read; if that is nothing, it says so.

- `there already` is a file that is here with the same content. It isn't written again, and
  isn't loaded if the store knows its MD5. So run the command again to get what is
  missing.
- `not saved` says why, and the others are saved all the same. The command then ends with an
  error. This happens to a file that is here with other content: with `-overwrite` the new one
  takes its place. It also happens where something here is in the way, such as a
  directory with the file's name, or a link that leads out of `DIRECTORY`: nothing is
  written outside of it, also with `-overwrite`.

Each file takes its name only once it is whole, so you can stop the command at any time.

## Files on your computer

`flyerbase-emulator` serves this API too, at its own address and with nothing else to start.
Your ruleset decides, so it needs the actions for files. This one gives each user the folder
`users/{uid}`:

```sh
mkdir -p files-rules
cat > files-rules/schema.cedarschema <<'EOF'
entity User = { roles: Set<String>, emailVerified: Bool };
entity Guest;
entity Agent = { roles: Set<String> };
entity Workload = { roles: Set<String> };
entity Folder in [Folder];
entity StorageObject in [Folder] = { path: String, owner?: User, size: Long, contentType: String };
action readObject, writeObject, deleteObject appliesTo {
  principal: [User, Agent, Workload, Guest],
  resource: [StorageObject],
  context: {},
};
EOF
cat > files-rules/files.cedar <<'EOF'
permit (principal is User, action, resource is StorageObject)
when { resource has owner && resource.owner == principal };
EOF
go run ./cmd/flyerbase-emulator -rules files-rules
```

In another shell, put a file, list it and get it back. The emulator takes a token without a
signature:

```sh
export FLYERBASE_STORAGE_URL=http://127.0.0.1:8090
export FLYERBASE_TOKEN=$(printf '{"sub":"alice"}' | base64 | tr -d '=' | tr '/+' '_-')
go build -o flyerbase ./cmd/flyerbase
echo hello > hello.txt
./flyerbase storage put uploads users/alice/hello.txt hello.txt
./flyerbase storage list uploads users/alice
./flyerbase storage get uploads users/alice/hello.txt again.txt
```

Or open it at its signed address, which needs no token:

```sh
curl -L -H "Authorization: Bearer $FLYERBASE_TOKEN" \
  "$FLYERBASE_STORAGE_URL/v1/buckets/uploads/objects/users/alice/hello.txt"
```

- A signed address begins with the emulator's own and is good for 15 minutes, or for as long
  as `-url-ttl` says, such as `-url-ttl 10s` to see what your app does after that.
- With `-data DIR` the files are in `DIR/files` and are there after a restart. Without it they
  are gone when the emulator stops. Their names on the disk aren't those that you gave them.
- A ruleset without the actions for files allows nobody anything with them. That is so for
  [`examples/quickstart/rules`](../examples/quickstart/rules) and for imported Firestore rules.
- Uploads and deletes wake functions, with a dispatcher beside the emulator:
  [Try your functions on your computer](functions.md#try-your-functions-on-your-computer).

## Rules

Each object is a `StorageObject` whose id is its path, with `path`, `size` and
`contentType` attributes, inside a chain of `Folder` entities, one per prefix:
`users/alice/flyers/jazz.png` is in `Folder::"users/alice/flyers"`, which is in
`Folder::"users/alice"`, which is in `Folder::"users"`. A path under an owner
folder (`users/{uid}/...`) also has `owner = User::{uid}`. So the Firebase rule

```text
match /users/{uid}/{allPaths=**} {
  allow write: if request.auth.uid == uid
    && request.resource.size < 5 * 1024 * 1024
    && request.resource.contentType.matches('image/.*');
}
```

becomes

```cedar
permit (principal is User, action == Action::"writeObject", resource in Folder::"users")
when {
  resource has owner && resource.owner == principal &&
  resource.size < 5242880 && resource.contentType like "image/*"
};
```

Uploads check `writeObject` against the declared size and type before any
bytes are read; downloads check `readObject` and deletes `deleteObject`
against the stored object. Firebase's `allow write` also covers deletes;
in Cedar the delete is its own action, so translate such a rule into both
(`action in [Action::"writeObject", Action::"deleteObject"]`) or allow the
delete separately. A schema without the `deleteObject` action denies every
delete.
The rules get the bucket's name in `context.bucket`. A rule that doesn't look at it applies to
every bucket alike.

The import can also take a `storage.rules` file as it is, with its conditions on the caller, the time, and the size and type of files:
[Importing Firebase's Storage rules](rules-storage.md).

### Names for the parts of a path

Firebase's rules give names to parts of a path, as in `match /tenants/{tenantId}/{file}`.
`-paths` does that here, with one or more paths and commas between them:

```sh
flyerbase-storage -paths '/tenants/{tenantId}/members/{memberId}/{file},/public/{rest=**}'
```

With the env chart the paths are the list `storage.paths`.

For every question about a file, the rules find the parts in `context.params`:

```cedar
permit (principal is User, action == Action::"readObject", resource in Folder::"tenants")
when {
  context has params && context.params has tenantId &&
  principal has token && principal.token has tenantId &&
  context.params.tenantId == principal.token.tenantId
};
```

- A path has to fit from its beginning to its end, to the letter. The first one above doesn't fit
  `tenants/t1/members/m1/x/a.pdf`, so that file has none of its names.
- `{rest=**}` can only be the last part. It is all that is left, with its slashes, and an empty
  text if nothing is.
- If several paths fit, all their names are there. A name that would have two values is left out,
  so a rule that needs it says no.
- Where no path fits, and without the flag, `context.params` is empty.

A path that isn't one stops the program at its start. So does a name that is twice in one path, or
`**` before the end. The schema says which names there can be, all of them optional:

```text
bucket?: String,
params?: { tenantId?: String, memberId?: String, file?: String, rest?: String },
```

A ruleset whose schema has neither decides as before.

### A file that isn't in a listing

With `readObject` the rules get `context.listing`: true if the question comes from a
listing, and false if somebody wants that one file. Firebase's `allow get` is
`!context.listing`, its `allow list` is `context.listing`, and its `allow read` is both,
a rule that doesn't ask. The schema says `listing?: Bool` in the context.

```cedar
permit (principal, action == Action::"readObject", resource in Folder::"shared")
when { context has listing && !context.listing };
```

`flyerbase storage get -recursive` saves what it finds, so it needs both the listing and the download.

## Events

After the bytes are stored, the API appends `dev.flyerbase.object.v1.finalized`
to the stream `FB_{P}_{E}_STORAGE` on subject
`fb.{project}.{env}.bucket.{bucket}.obj.{path tokens}`, one token per path
segment, so a trigger can filter on a prefix such as
`fb.demo.dev.bucket.uploads.obj.users.*.flyers.>`. The CloudEvents `subject` is
`buckets/{bucket}/objects/{name}`, and the data is:

```json
{"bucket": "uploads", "name": "users/alice/flyers/jazz.png", "size": 48213,
 "contentType": "image/png", "md5Hash": "gaC+jQbpismomaQC0bjoDQ==",
 "generation": "01MA26QH58CQ8NBNTF9KGEM51Z"}
```

A [registered](#registering-copied-objects) object's event also has
`timeCreated` when it was given.

A delete appends `dev.flyerbase.object.v1.deleted` on the same subject before
the bytes are removed. Its data describes the object that was deleted,
including the `generation` it had. If the store fails after the event, the
object is still there and a retry deletes it and appends the event again, so
consumers see a delete at least once.

The envelope carries the uploader (`authtype`, `authid`, and for agents
`onbehalfof` and `agentrevision`), the ruleset revision that allowed it, and
the trace context. A consumer fetches the bytes with a signed URL from the
`GET` endpoint, using its own token.

## Registering copied objects

During a migration, existing objects are copied into the store directly, with
Storage Transfer Service or `rclone`, under `{bucket}/{name}` in the physical
bucket. Such an object has bytes but has never been uploaded: no rule allowed
it and no event announced it. Registering it does both.

```http
POST /v1/buckets/uploads/objects/users/alice/flyers/jazz.png
Content-Type: application/json

{"timeCreated": "2024-03-01T10:00:00.123456Z"}
```

- The caller needs `writeObject` on the path, checked against the stored size
  and content type.
- It appends `object.v1.finalized` as an upload does. The data also has
  `timeCreated`, the original creation time, when the body gives one.
  `"noEvent": true` registers the object without an event, for buckets whose
  triggers should not run on old objects.
- The event id becomes the object's generation, stored in the object's
  metadata (`x-amz-meta-fb-generation`). Uploads store theirs the same way.
  Registering an object that has a generation does nothing and returns 200,
  so a re-run, or an object the bridge already uploaded, is skipped.
- `md5Hash` comes from the store's ETag and is left out for objects copied in
  as multipart uploads.
- The event is appended before the mark is written. A crash in between leaves
  the object unmarked, and the next run registers it again: one event too
  many, never one too few.

### Importing a prefix

`flyerbase storage import` registers every object under a prefix, in name
order, after a bulk copy:

```sh
rclone copy firebase:acme-prod.appspot.com seaweed:fb-acme-prod/uploads
flyerbase storage import -project acme -env prod -dry-run uploads users/
flyerbase storage import -project acme -env prod uploads users/
```

- It talks to the store and NATS directly, like `flyerbase hosting`, as the
  operator `flyerbase-cli`. Whoever runs it holds the store's keys already, so
  it checks no rules unless `-rules` names the rules engine. Give it the same `-paths` as
  the service then, so that the rules find the [names](#names-for-the-parts-of-a-path).
- Each object's `timeCreated` is rclone's `mtime` metadata when the copy kept
  it, otherwise when the store wrote the object. Registering keeps the other
  metadata.
- Objects registered before, or uploaded, are reported as `known`, so a
  re-run only registers what is new. A failed object is reported and the walk
  goes on; the command then exits non-zero. `-start-after NAME` resumes after
  an object name.
- `-no-event` registers without events, and `-json` prints one line per
  object and then the counts.
- `-dry-run` prints for each object what the run would do and changes nothing.
  With `-rules` it asks the rules as well, so those that they refuse are
  `failed`, and the command exits non-zero.

## Comparing files with their records

The bytes are in the store, and what is known of them is in the stream `FB_{P}_{E}_STORAGE`.
After a [loss](operations.md#a-whole-region-lost), or a move to another store, the two can be
of different moments. `flyerbase storage check [bucket] [prefix]` compares each file with the
last event about it, prints those that don't match, and changes nothing:

| Word | Meaning | What to do |
|---|---|---|
| `missing` | Recorded, but not in the store | Bring it back from another copy, or upload it again |
| `older` | The store has the content from before the last recorded upload | The same |
| `returned` | Deleted, but in the store | Delete it again |
| `newer` | Uploaded after the last event about it, and that event is lost | The file is good. Functions that wait for the event didn't get it |
| `unrecorded` | No event names it: the event is lost, or it was registered with `-no-event` | The same |
| `unregistered` | It has no mark: it was copied in and not registered yet, or a copy left the metadata out | [Import](#importing-a-prefix) registers it |

It ends with an error if a file is `missing`, `older` or `returned`. It reads the store and
NATS directly, asks for each file's metadata once, and keeps the names of all files in memory.
A file that changes while it runs is looked at again.

## Configuration

| Flag | Default | |
|---|---|---|
| `-store` | `s3` | `nats` keeps the files in the event log's NATS, see [below](#without-a-bucket) |
| `-nats-size` | 104857600 | with `-store nats`, how many bytes all files may take |
| `-public-url` | none | with `-store nats`, what signed addresses begin with |
| `-s3-endpoint` | `http://seaweedfs-s3:8333` | S3 API of the store |
| `-s3-public-endpoint` | the endpoint | host used in signed URLs, when callers reach the store elsewhere |
| `-s3-bucket` | `fb-{project}-{env}` | physical bucket; logical buckets are prefixes |
| `-create-bucket` | false | create it on start (local only) |
| `-paths` | none | names for parts of a file's path, see [above](#names-for-the-parts-of-a-path) |
| `-cors-origins` | none | pages that may call the service from a browser, see [below](#pages-at-another-address) |
| `-issuer`, `-audience`, `-jwks`, `-trust-payload-header` | | as for the [Data API](data-api.md#configuration) |

### Without a bucket

`-store nats` (`storage.store: nats` in the chart) keeps the files in an object store in the environment's own
NATS account. An app then needs no bucket and no keys, and its files are in an
[export](projects.md#take-an-app-elsewhere) too. It suits few and small files:

- All files together have `-nats-size` bytes, 100 MiB by default. They count for the account's room, like the event log:
  give the account more than that. An upload that doesn't fit gets a 507.
- A file is in memory while it is uploaded or opened, so the chart sets `-max-size` to 10 MiB here.
- One replica writes. The chart refuses more.

Signed addresses lead to the service itself, at `/_files/`, and begin with `-public-url`. `flyerbase-front` has that path for
each app. At another edge, send it to `flyerbase-storage:8080`. Since it can be the app's own address and anybody
may have uploaded the file, a browser runs nothing in it: every answer has the policy `sandbox`, and only pictures, sound,
video and plain text open in the browser. The rest is downloaded. Whoever has an address can open the
file until it expires, as with a bucket.

### Pages at another address

`-cors-origins=https://app.example.com,http://localhost:5173` lets pages at these addresses
upload, list, link and delete files from a browser. The rules for an address are those of
the [Data API](data-api.md#pages-at-another-address).

A signed link leads to the store and not to this service, so the flag has no say there. An
`<img>`, a `<video>` or a plain link can use it from any page. For a page that reads the
file with `fetch`, the store itself has to allow the page's address in its own CORS setting,
such as the CORS configuration of an S3 bucket.

### Keys

Keys come from `S3_ACCESS_KEY_ID` and `S3_SECRET_ACCESS_KEY`. Locally they are
`fbtest` / `fbtestsecret` (`deploy/dev/seaweedfs.yaml`); CI runs the same
SeaweedFS version and sets `FLYERBASE_TEST_S3` so the S3 test runs against it.

On **Google Cloud Storage** they are the two halves of an [HMAC
key](https://docs.cloud.google.com/storage/docs/authentication/managing-hmackeys) of a service account
that has the role `roles/storage.objectUser` on the bucket, and nothing else. An organization policy
`storage.restrictAuthTypes` that forbids such keys must leave this project out:

```sh
gcloud storage hmac create fb-storage@PROJECT.iam.gserviceaccount.com
kubectl create secret generic flyerbase-storage-s3 \
  --from-literal=S3_ACCESS_KEY_ID=GOOG1E... --from-literal=S3_SECRET_ACCESS_KEY=...
```

The OpenTofu module of [flyerbase-infra](https://github.com/ns-consult/flyerbase-infra#the-key-for-the-buckets)
makes the buckets, the account and the key, and its README has the command that puts the key into that Secret.

Set `-s3-endpoint https://storage.googleapis.com` and `-s3-region auto`, as the chart does by default.
The tests send every kind of request through a stand-in for Google's front end, which changes headers
on the way. The workflow
[`cloud-storage`](../.github/workflows/cloud-storage.yml) runs Storage, import and hosting against a real
bucket every week. In a fork it needs a bucket and an account of its own, since whoever can change
a workflow in the repository can use the key:

```sh
gcloud storage buckets create gs://BUCKET --location=us-central1 --uniform-bucket-level-access
echo '{"rule": [{"action": {"type": "Delete"}, "condition": {"age": 1}}]}' > one-day.json
gcloud storage buckets update gs://BUCKET --lifecycle-file=one-day.json
gcloud iam service-accounts create fb-storage-test
gcloud storage buckets add-iam-policy-binding gs://BUCKET \
  --member=serviceAccount:fb-storage-test@PROJECT.iam.gserviceaccount.com --role=roles/storage.objectUser
gcloud storage hmac create fb-storage-test@PROJECT.iam.gserviceaccount.com
gh variable set GCS_TEST_BUCKET --body BUCKET
gh secret set GCS_TEST_KEY_ID
gh secret set GCS_TEST_SECRET
```
