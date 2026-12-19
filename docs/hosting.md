# Hosting: releases and channels

Flyerbase's counterpart of Firebase Hosting (issue #152). A site is a tree of
static files. Code is in [`internal/hosting`](../internal/hosting).

This is part 1: releases, channels and the hosting server. Rewrites to
functions, redirects and headers (part 2) and the `flyerbase hosting` CLI,
chart and edge route (part 3) follow.

## Releases

A deploy scans a directory into a manifest: every file by URL path with its
SHA-256, size and content type. Files whose name starts with a dot, and
hidden directories, are left out. Each file is stored once in object storage
under its hash, so a file shared by many releases, or deployed again, is not
uploaded again. The release id is a hash of the manifest itself, so deploying
the same files twice gives the same release.

| Object | Key |
| --- | --- |
| File | `hosting/sites/{site}/blobs/{sha256}` |
| Release manifest | `hosting/sites/{site}/releases/{release}.json` |

Files are limited to 32 MiB each. Site and channel names use lower case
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
the last 50 moves per channel as its history. Moves publish with the
subject's expected last sequence, so two deploys racing on one channel can't
both win: the loser gets a conflict and tries again. Pointing a channel at
the release it already serves publishes nothing.

A rollback points the channel at an earlier release, by default the one
before the current one, and sets `rolledBackTo`. Because files and manifests
are immutable, a rollback is one event and takes effect at once.

Unlike Firebase Hosting, preview channels and live are the same mechanism:
promoting a preview is releasing its release id on `live`.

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
the release has one.

Every response carries `X-Flyerbase-Release` and an `ETag` of the file's
hash; `If-None-Match` gets 304. HTML is `Cache-Control: no-cache`, so a new
release shows on the next load, and other files are cached for an hour.
Manifests and file bodies are cached in memory (file bodies up to 256 MiB,
least recently used first out), which is safe because both are immutable.
Only GET and HEAD are served.
