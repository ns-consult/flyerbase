# Hosting: releases and channels

Flyerbase's counterpart of Firebase Hosting (issue #152). A site is a tree of
static files. Code is in [`internal/hosting`](../internal/hosting).

The env chart runs `flyerbase-hosting` when `hosting.enabled` is set, and
the edge's `hosting` route sends site hosts to it with no token check
([edge](edge.md)).

## Releases

A deploy scans a directory into a manifest: every file by URL path with its
SHA-256, size and content type. Files whose name starts with a dot, and
hidden directories, are left out. Each file is stored once in object storage
under its hash, so a file shared by many releases, or deployed again, is not
uploaded again. The release id is a hash of the manifest itself, so deploying
the same files twice gives the same release.

| Object | Key |
| --- | --- |
| File | `_hosting/sites/{site}/blobs/{sha256}` |
| Release manifest | `_hosting/sites/{site}/releases/{release}.json` |

The `_hosting` prefix is not a valid Storage API bucket name, so the Storage
API can't read or overwrite release objects. Files are limited to 32 MiB each. Site and channel names use lower case
letters, digits and `-`, at most 63 characters.

## Channels

A channel, such as `live` or `pr-12`, points at a release. Moving it is a
`dev.flyerbase.hosting.v1.released` event on the env's stream
`FB_{P}_{E}_HOSTING`, subject `fb.{p}.{e}.hosting.{site}.{channel}`:

```json
{"site": "www", "channel": "live", "release": "3f9c0a1d2b4e5f60",
 "previousRelease": "a1b2c3d4e5f60718", "files": 12}
```

The subject's last message is what the channel serves, and the stream keeps
the last 50 moves and removals per channel as its history. Moves publish with the
subject's expected last sequence, so two deploys racing on one channel can't
both win: the loser gets a conflict and tries again. Pointing a channel at
the release it already serves publishes nothing, unless a deploy
[changes its end](#previews-that-end-by-themselves).

A rollback points the channel at an earlier release, by default the one
before the current one, and sets `rolledBackTo`. Because files and manifests
are immutable, a rollback is one event and takes effect at once.

Unlike Firebase Hosting, preview channels and live are the same mechanism:
promoting a preview is releasing its release id on `live`.

### Taking a preview down

`flyerbase hosting remove www pr-12` takes a preview channel down. Like a
move, that is one event on the channel's subject, published with the
subject's expected last sequence: a `dev.flyerbase.hosting.v1.removed`, whose
`previousRelease` is what the channel served:

```json
{"site": "www", "channel": "pr-12", "previousRelease": "3f9c0a1d2b4e5f60"}
```

Every running hosting server then answers 404 for the channel, and
`flyerbase hosting channels www` no longer lists it. The site's other
channels and the stored releases stay as they are. The next deploy or release
to the channel brings it back, and its history still has what it served
before. If a release or a rollback of the channel lands at the same moment,
one of the two gets a conflict: a release that nobody has seen is never taken
down, and a removal is never undone by a move that didn't know of it.

A channel that the site doesn't have is an error, and so is `live`: it is the
site itself. The command needs NATS alone, no key to the object store.

### Previews that end by themselves

`flyerbase hosting deploy www ./dist -channel pr-12 -expires 7d` publishes a
preview that ends seven days later. `-expires` takes a whole number above zero
and one of `d`, `h`, `m` and `s`, such as `7d`, `12h`, `30m` or `90s`. `live`
never ends, so a deploy to it with `-expires` is refused. The command prints
the end, and the event has it as `expires`, a whole second in UTC:

```json
{"site": "www", "channel": "pr-12", "release": "3f9c0a1d2b4e5f60",
 "files": 12, "expires": "2027-01-03T08:00:00Z"}
```

From then on the channel is as one that was taken down: every hosting server
answers 404 for it, and `flyerbase hosting channels www` no longer lists it.
Nobody has to do anything for that, and no event is published: servers and
commands compare the end in the channel's last event with their own clock. The
next deploy or release brings the channel back.

The end is the channel's, not the release's. Each deploy sets it anew, to what
`-expires` says or to none without it, also when the files are the same: that
move has the same release, the new end, and the `previousRelease` of the move
before, so a rollback goes where it would have gone. `release` and `rollback`
leave the end as it is, and another channel that gets the release has no end
from it. A preview can still be taken down before its end.

## Hosting server

The server follows the hosting stream with an ordered consumer, last message
per subject, so it knows every channel's release and switches as soon as a
move lands, with no restart. It maps a request's host to a site and channel:

- Configured hosts, such as `www.example.com` serving site `www` channel
  `live`.
- With a preview domain, `{site}--{channel}.{domain}` for every channel, such
  as `www--pr-12.preview.example.com`.

Paths resolve like Firebase Hosting's clean URLs: `/about` serves
`/about`, `/about.html` or `/about/index.html`, and `/docs/` serves
`/docs/index.html`. A missing path serves `/404.html` with status 404 when
the release has one. A site can have each page [at one address
only](#one-address-for-each-page).

Every response carries `X-Flyerbase-Release` and an `ETag` of the file's
hash; `If-None-Match` gets 304. HTML is `Cache-Control: no-cache`, so a new
release shows on the next load, and other files are cached for an hour.
Manifests and file bodies are cached in memory (file bodies up to 256 MiB,
least recently used first out), which is safe because both are immutable.
Only GET and HEAD are served.

### Compression

A browser that takes `gzip` gets text compressed: HTML, CSS, JavaScript, JSON,
XML, SVG, WebAssembly, plain text and web app manifests, from 1,024 bytes on.
The page for 404 and a rewrite's file are too. Pictures, videos, fonts and other
files go out as they are, and so does a file that wouldn't get smaller. There is
nothing to set up.

- The compressed form has an `ETag` of its own, the file's with `-gzip` at its
  end, and `If-None-Match` with it gets 304.
- Every answer that depends on what the browser takes says `Vary:
  Accept-Encoding`, after what the site's config has in `Vary`.
- `Content-Length` is that of what is sent, also for `HEAD`.
- Each file is compressed once, when it is first asked for, and kept in memory
  within the same 256 MiB.
- A path for which the config sets `Content-Encoding` is left alone: its files
  are compressed already. Answers of functions pass through unchanged.

### Parts of a file

A browser that plays a video asks for a part of it at a time, and a download that
broke off goes on where it stopped. Every file says `Accept-Ranges: bytes`, and a
`GET` with one range, such as `Range: bytes=1000-1999`, `bytes=1000-` or
`bytes=-500`, gets 206 with that part and its `Content-Range`.

- A range that ends behind the file ends with it. One that begins behind it gets
  416 with the file's length, as does every range of an empty file.
- With `If-Range` and the file's `ETag`, the part comes only if the file is still
  the same, and else the whole one.
- A range that can't be read, several ranges at once and another unit get the
  whole file. So does a `HEAD`, and a missing path gets the whole page for 404.
- A part is always one of the file as it was deployed, never of its compressed
  form.

## Redirects, rewrites and headers

A site config has the shape of the `hosting` section of Firebase's
`firebase.json`, and a project's existing `firebase.json` is read as is
(what that covers is [below](#what-a-firebasejson-brings)):

```json
{
  "redirects": [
    {"source": "/blog/:slug*", "destination": "/posts/:slug"},
    {"regex": "/u/(?P<id>[0-9]+)", "destination": "/users/:id", "type": 302}
  ],
  "rewrites": [
    {"source": "/api/**", "function": "api"},
    {"source": "**", "destination": "/index.html"}
  ],
  "headers": [
    {"source": "**/*.@(js|css)", "headers": [{"key": "Cache-Control", "value": "max-age=31536000"}]}
  ]
}
```

The config is stored in the release manifest, so changing it is a new
release, and a rollback restores the old rules along with the old files. It
is checked at deploy: unknown fields are refused, every pattern must compile,
a rewrite sets exactly one of `destination` and `function`, and headers that
the server owns (`Content-Length`, `Content-Type`, `ETag`, ...) can't be set.

Patterns are a `source` glob or an RE2 `regex` matched against the whole
path:

| Glob | Matches |
| --- | --- |
| `**` | any number of path segments |
| `*`, `?` | any characters, or one character, within a segment |
| `{js,css}`, `@(js\|css)` | either alternative |
| `:name` | one segment, captured for the destination |
| `:name*` | the rest of the path, captured |

Named groups in a `regex` are captured the same way.

Requests resolve in Firebase Hosting's order, the first matching rule of
each kind winning:

1. Redirects, 301 unless `type` is 302, with `:name` filled in.
2. Static files, with clean URLs as above. With `trailingSlash` a page's other
   address is sent to the one that it has.
3. Rewrites: a `destination` serves that file of the release, and a
   `function` sends the request, with any method, its path, query and body,
   to the Function's in-cluster URL. `X-Forwarded-Host` carries the site's
   host. An answer without a `Cache-Control` gets `private`, as on Firebase.
   The function can have [its name on Firebase](#functions-in-rewrites).
4. `/404.html`, then a plain 404.

Static files are served for GET and HEAD only; other methods reach a site
only through a function rewrite. Header rules add their headers to static
responses, matched on the requested path.

The config's cache headers are for files that are there. A 404 and a page in place of
a missing script are `no-cache`, whatever the config says ([why](#a-cdn-in-front)).

### Functions in rewrites

A rewrite names the `Function` resource, whose name has no capitals. A name as Firebase
has it becomes one when the site is deployed: `placeOrder` is `place-order`,
`webhook-onPaid` is `webhook-on-paid`, `getURLFor` is `get-url-for` and `my_fn` is `my-fn`.
[The kit for a whole codebase](../migrate/firebase-bridge/README.md#deploy-a-whole-codebase)
gives its resources the same names. If you write them yourself, name them so, or put the
name that a resource has into the rewrite. The
[`http.name`](functions.md#public-functions) of a function plays no part here.

Firebase's longer form works too:
`"function": {"functionId": "placeOrder", "region": "europe-west1", "pinTag": true}`.
`region` and `pinTag` are skipped: a function runs where its environment is, and a site's
rollback doesn't bring back an older revision of a function.

### One address for each page

With `"trailingSlash": true` or `"trailingSlash": false` beside `redirects`,
every page has one address. For the page in `/about.html` or
`/about/index.html`:

| Request | `true` | `false` |
| --- | --- | --- |
| `/about` | 301 to `/about/` | the page |
| `/about/` | the page | 301 to `/about` |

Where a release has both files, `/about/` shows `/about/index.html` and
`/about` shows `/about.html`. The query goes along. The 301 is `Cache-Control:
no-cache`, so a later release, or a rollback, can have the setting the other way
around. All else stays where it is: the home page, a file by its own name such as
`/logo.png` or `/about.html`, and what only a rewrite answers.

The site's own redirects still come first, as they are written. But one that leads
back to where it came from, such as `/blog/:slug` to `/blog/:slug/`, counts for
nothing then: the setting says where the slash is.

### Firebase settings

A site on Firebase Hosting can load its Firebase settings from the site itself, in
place of having them in its code. For that, put them beside `redirects`:

```json
{
  "firebaseConfig": {"projectId": "my-app", "apiKey": "...", "appId": "..."}
}
```

- `/__/firebase/init.json` answers with that object.
- `/__/firebase/init.js` is a script that calls `firebase.initializeApp` with it.
  Load the Firebase SDK before it.

Everybody who can open the site can read `firebaseConfig`, so put no secret in it. Its
values are texts; a deploy refuses anything else and names the key.

The settings belong to the release: a preview channel has its own, and a rollback brings
the old ones back. So both addresses are `Cache-Control: no-cache`, also where a header
rule says something else. They come before redirects and rewrites, but a file of the site
at one of them wins. With a `firebaseConfig`, no rewrite answers anything else under
`/__/`. Without one, both addresses are a 404 unless the site answers them itself.

## A CDN in front

A CDN may keep what the hosting server's `Cache-Control` allows. Let it go by that
header, and don't give it a time of its own for all answers or for `*.js`: the server
sees to it that no wrong answer, and nobody's own, is kept for others.

| Answer | `Cache-Control` | May the CDN keep it? |
| --- | --- | --- |
| A file that is there | the config's, else an hour, or `no-cache` for HTML | Yes, as the header says |
| A page that a rewrite shows at an address such as `/orders/17` | the config's, else `no-cache` | Yes, as the header says |
| HTML that a rewrite shows at an address such as `/assets/app.3f2a.js` | `no-cache` | Only if it asks the server each time |
| A 404 of the site | `no-cache` | Only if it asks the server each time |
| A function's answer | the function's, else `private` | Only if the function says so |
| A function's answer that sets a cookie | `private, no-cache` | No |
| An error: no site or release at this host, a function that can't be reached | `no-store` | No |

The third row is why a cache can keep scripts for a year. After a release the old
`/assets/app.3f2a.js` is gone, and a rewrite of `**` answers with `index.html` for it. If
a CDN kept that page as the script, everybody would get it, also after a rollback has
brought the script back. It is about addresses whose last part ends like another kind of
file than `.html`.

Where an answer is `no-cache`, `private, no-cache` or `no-store` for one of these reasons,
the headers `Expires`, `CDN-Cache-Control` and `Surrogate-Control` are left out too. The
config's other headers stay.

The CDN has to keep each host, path and query apart, so all three belong in its cache
key:

- **Host**: one server has many sites and [previews](#channels) with the same paths. Pass
  the visitor's `Host` on, too, since the server finds the site by it.
- **Path**: as it is, with upper and lower case.
- **Query**: a function gets it and can answer differently.

It also has to heed `Vary: Accept-Encoding`, which [compressed](#compression) files have.
A release doesn't clear a CDN. What it may keep it goes on serving until the time is up,
so give a long one only to files whose name changes with what is in them.

## What a firebase.json brings

| In the `hosting` section | Here |
| --- | --- |
| `redirects`, `rewrites`, `headers` | followed, as above |
| `ignore` | followed: `deploy` and `serve` leave those files out and say how many |
| `public`, `site`, `target`, `predeploy`, `postdeploy` | skipped: the command names the site and the directory, and runs no scripts |
| a list of several sites | followed: the entry whose `site` or `target` is the name of the site is [the one that counts](#several-sites-in-one-firebasejson) |
| `cleanUrls` | skipped: clean URLs are always on |
| `trailingSlash` | followed: with `true` a page is at `/about/`, with `false` at `/about`, and [the other address leads there](#one-address-for-each-page) |
| `firebaseConfig` | not a key of Firebase's own, which knows the settings of its project: [add it](#firebase-settings) if the site loads `/__/firebase/init.js` |
| `i18n`, `appAssociation`, a rewrite to Cloud Run (`run`) and any other key | refused so far: the deploy stops |

Without an `ignore` list, the defaults that Firebase documents hold: `firebase.json`,
`**/.*` and `**/node_modules/**`. `"ignore": []` ignores nothing. Hidden files and
links are left out in any case, and without a `firebase.json` nothing else is.

An `ignore` pattern matches as in Firebase's own command: against the whole path below
the directory, in upper and lower case as written. That is not quite a `.gitignore`:

| Pattern | Leaves out |
| --- | --- |
| `*.map` | the source maps at the top, not those in `js/` |
| `**/*.map` | every source map |
| `drafts/**`, `drafts`, `/drafts` | all that is in `drafts` at the top |
| `**/drafts` | all that is in any `drafts` |

Firebase's command publishes the files in `drafts` if the pattern is only the name, or starts
with `/`; here they stay back. `*`, `**`, `?`, `[a-z]`, `[!a]`, `{a,b}`, `@(a|b)` and a `\`
before a character to take it as it is are supported. A deploy refuses what it can't follow,
such as a pattern that starts with `!`.

### Several sites in one firebase.json

If `hosting` is a list, each entry in it is one site, named by its `site`, its `target`, or both:

```json
{
  "hosting": [
    {"site": "shop", "redirects": [{"source": "/sale", "destination": "/offers"}]},
    {"target": "blog", "ignore": ["drafts/**"]}
  ]
}
```

```sh
flyerbase hosting deploy shop ./shop -config firebase.json
flyerbase hosting serve ./blog -config firebase.json -site blog
```

`deploy` takes the entry with the name of the site, and `serve` the one that `-site` names, with
its redirects, rewrites, headers, `trailingSlash`, `firebaseConfig` and `ignore` list. The other entries play no part, so a mistake in
one of them stops nobody. If no entry has the name, the command says which names there are. That
is an error, and so is a name that two entries have. `serve` needs no `-site` if the list has only one site. A `firebase.json`
with one section in place of a list is for any site, whatever its name.

## CLI

```sh
export S3_ACCESS_KEY_ID=... S3_SECRET_ACCESS_KEY=...
flyerbase hosting serve ./dist -config firebase.json        # try it on your own computer first
flyerbase hosting deploy www ./dist -config firebase.json -dry-run   # what would that change?
flyerbase hosting deploy www ./dist -config firebase.json   # upload, point live at it
flyerbase hosting deploy www ./dist -channel pr-12          # a preview channel
flyerbase hosting deploy www ./dist -channel pr-12 -expires 7d   # one that ends by itself
flyerbase hosting release www live 3f9c0a1d2b4e5f60         # promote a release
flyerbase hosting diff www live                             # what would a rollback change?
flyerbase hosting rollback www live                         # back to the previous release
flyerbase hosting remove www pr-12                          # take a preview down
flyerbase hosting channels www
flyerbase hosting history www live
```

`deploy -no-release` uploads without moving a channel. Every command takes
`-nats`, `-project`, `-env` and `-json`; deploy and the moves also take
`-s3-endpoint`, `-s3-bucket` and `-s3-region`.

### Deploying from CI

With `-url`, the command goes through the environment's own API instead of NATS and
the bucket. It needs no secret: the CI service signs a token that says which job this is,
and the Auth API exchanges it for one that deploys the sites and channels you list, for
10 minutes at most ([how to list them](auth-api.md#a-credential-that-can-only-deploy)).
Set `hosting.deployApi: true` in the env chart. Then in GitHub Actions:

```yaml
jobs:
  deploy:
    runs-on: ubuntu-latest
    environment: production
    permissions:
      contents: read
      id-token: write   # the job may ask GitHub for its identity token
    steps:
      - uses: actions/checkout@v6
      - run: npm ci && npm run build
      - run: flyerbase hosting deploy www ./dist -config firebase.json -url https://api.example.com -project acme -env prod
```

- Every command above but `serve` works so, with the same output. `channels` lists only
  the channels that the credential is for.
- `-project` and `-env` make the audience that the job asks GitHub for, `fb-acme-prod`
  here. It must be the one in the Auth API's config; `-audience` sets another.
- With another CI service, put the job's identity token in `$FLYERBASE_JOB_TOKEN` or in a
  file for `-job-token-file`. In GitLab that is a job's `id_tokens`.
- `-auth-url` is the Auth API, by default `/auth` below `-url`, where the
  [edge](edge.md) has it.
- Only files that the site hasn't stored yet are sent. The API checks the hash of each,
  stores a release only once all its files are there, and never changes a stored one.
- When two jobs move one channel at the same moment, one of them fails with `channel moved
  concurrently`. A job that starts later replaces what an earlier one released, so use
  [concurrency groups](https://docs.github.com/en/actions/concepts/workflows-and-actions/concurrency)
  if the order of commits matters.
- [`flyerbase hosting history`](#cli) names the credential of each move, and
  [`flyerbase changes`](security-controls.md) also the run that used it.
- A release has at most 50,000 files, each of 32 MiB at most. The gateway gives a request
  30 seconds to arrive, so a file of 32 MiB needs a line that sends 9 Mbit/s.

The requests, each with `Authorization: Bearer {deploy token}`. An error is
`{"error": "...", "message": "..."}`.

| Request | What it does |
|---|---|
| `PUT /v1/sites/{site}/files/{sha256}` | stores a file under the hash of its content |
| `POST /v1/sites/{site}/releases` | takes a release's list of files and its config; answers with `missing`, the hashes to send first, or with `release`, its id |
| `GET /v1/sites/{site}/channels` | the channels and what each serves |
| `GET /v1/sites/{site}/channels/{channel}/history` | the channel's moves and removals |
| `POST /v1/sites/{site}/channels/{channel}/compare` | what a `manifest`, a stored `release` or, with neither, a rollback would change |
| `POST /v1/sites/{site}/channels/{channel}/release` | points the channel at `release`; `expires` is a time or `never` |
| `POST /v1/sites/{site}/channels/{channel}/rollback` | goes back to `release`, or to the one before |
| `DELETE /v1/sites/{site}/channels/{channel}` | takes a preview down |

### What a deploy would change

With `-dry-run`, `deploy` says what it would change on the channel, and changes
nothing: it uploads nothing, moves no channel and makes no stream.

```console
$ flyerbase hosting deploy www ./dist -config firebase.json -dry-run
www/live compared with release 7a38238c09da4210:
new file: /winter.html
changed file: /index.html
gone file: /summer.html
changed rules: redirects, headers
unchanged files: 2
Nothing was deployed.
```

- It compares with the release that the channel serves now, for a preview with
  `-channel`. Where the channel serves nothing, every file is new.
- A file is changed if its content or its content type is another one. The rules
  are compared by kind, and their order counts, since the first one that fits
  decides.
- If all is the same, it prints `nothing would change`. The exit status is 0 either way.
- It refuses what a deploy refuses, in the same words, and needs the same keys to
  the object store. If it can't read what the channel serves, that is an error.
- `-json` prints one object with `site`, `channel`, `release` (left out if the
  channel serves nothing), the lists `new`, `changed`, `gone` and `rules`, and
  the number `unchanged`.

### What a rollback would change

`diff` says the same of a rollback before you do it, and changes nothing either. It
compares the release that the channel serves now with the one that `rollback` would
go back to, or with any stored release that you name:

```sh
flyerbase hosting diff www live
flyerbase hosting diff www live 3f9c0a1d2b4e5f60
```

```text
www/live release 3f9c0a1d2b4e5f60 compared with release 7a38238c09da4210:
new file: /summer.html
changed file: /index.html
gone file: /winter.html
unchanged files: 2
```

A new file is one that would be back, and a gone one is only in the release that the
channel serves now. With `-json` there is one more key, `to`, with the release that it
would go to. A channel without an earlier release, or a release that isn't stored, is an error.

## Trying a site on your own computer

```sh
flyerbase hosting serve ./dist -config firebase.json
Serving ./dist at http://localhost:5000 (Ctrl-C stops it)
```

`serve` answers as the hosting server will after a deploy of the same
directory with the same config: the same clean URLs, redirects, rewrites,
headers, ETags, compression, parts of files and 404 page, for the same files,
without those that the config's `ignore` list names. It needs no NATS, no bucket
and no keys. These things differ:

- What you change, add or remove in the directory or in the config shows on
  the next reload, so nothing is cached: where the config sets no
  `Cache-Control`, it is `no-cache`.
- What a deploy refuses is an error at the start, in the same words. If a
  change makes the site one that a deploy would refuse, the pages say why until
  it is mended.
- A rewrite to a Function answers 502 with a page that names the Function.

It listens on `localhost:5000`, which nobody else in your network can reach.
`-addr` takes another address: `localhost:0` finds a free port, and `:5000`
lets a phone in the same network see the site too.

## Server

`flyerbase-hosting` serves sites on `-addr` and `/healthz` (ready once it
has caught up with the stream) and `/metrics` on `-admin-addr`:

```sh
flyerbase-hosting -project demo -env dev \
  -hosts www.example.com=www/live,example.com=www/live \
  -preview-domain preview.example.com \
  -function-url 'http://{name}.fb-demo-dev.svc.cluster.local'
```

`-function-url` is where function rewrites go, with `{name}` replaced by the
Function's name; without it, function rewrites answer 502.

## A CDN or cache in front

Point the CDN at the site's host on [your edge](edge.md#your-own-domains), and
the domain that people use at the CDN.

- **The host.** Name the domain in `hosting.hosts` too and let the CDN send it on
  as the `Host` header, since the host picks the site and its channel.
- **Keep to `Cache-Control`.** Turn off settings that make the CDN keep files for a
  time of its own. HTML is `no-cache`: the CDN may store it but has to ask each
  time, and gets a short 304 when nothing changed. So a promotion or a rollback
  shows on the next load.
- **Files that aren't HTML** may be kept for an hour. With a hash in the name, as
  bundlers make them, that is right: a new release has other names. A file that
  keeps its name can be an hour old after a move, at the CDN and in browsers. Give
  such files `no-cache` in the config's [`headers`](#redirects-rewrites-and-headers):

  ```json
  {"headers": [{"source": "/sw.js", "headers": [{"key": "Cache-Control", "value": "no-cache"}]}]}
  ```

- **The CDN must keep the compressed and the plain form apart**, by `Vary:
  Accept-Encoding`.
- **Limits by address.** Every request then comes from the CDN's addresses, which
  share one limit. Tell the edge where the real address is
  ([requests per client](edge.md#requests-per-client)).
- **The certificate** of the host at your edge is still renewed there. Let's
  Encrypt's check asks for `/.well-known/acme-challenge/...` over plain HTTP, so
  the CDN has to pass that path on.

To see what is served, look at `X-Flyerbase-Release`: after a rollback it
names the old release on every HTML page, through the CDN too.

## In the env chart

```yaml
hosting:
  enabled: true
  hosts:
    www.example.com: www/live
  previewDomain: preview.example.com   # www--pr-12.preview.example.com
  deployApi: true                      # deploys over HTTPS, for CI
```

Files come from the env bucket (`storage.bucket` unless `hosting.bucket` is
set) with the Storage API's S3 settings. With `store: nats` they are in an object store of the
environment's own NATS account instead, and it needs no bucket. That suits small sites: every
file that was ever released counts for the size of the event log. Deploy to it through the deploy API. Function rewrites go to
`http://{name}.<namespace>.svc.cluster.local` unless `hosting.functionURL` is
set. With `edge.enabled` the hosts are served over HTTPS, with certificates that
renew by themselves ([your own domains](edge.md#your-own-domains)). The
end-to-end test (`hack/e2e.sh`) deploys a site with the CLI,
previews a second release on `pr-1`, follows a function rewrite to a Function,
promotes and rolls back.
