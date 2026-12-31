# Quickstart

Write and read your first documents in a few minutes, on your own machine,
with nothing installed but Go. This runs `flyerbase-emulator`: the commit
log, rules, Data API and realtime gateway in one process, like Firebase's
emulators. To run the whole platform on Kubernetes instead, see
[Getting started](https://flyer-base.com/docs/getting-started/) and the
[development cluster](dev.md).

**Using a coding tool?** Paste [one prompt](https://flyer-base.com/start/) into it
instead, and it builds you a small live app from
[`examples/start`](../examples/start/GUIDE.md).

You need Go (any version from 1.21; it fetches the version the repository
pins) and, for the JavaScript parts, Node 22.

## 1. Start the emulator

```sh
git clone https://github.com/ns-consult/flyerbase.git
cd flyerbase
go run ./cmd/flyerbase-emulator -rules examples/quickstart/rules -types notes=Note
```

The first run compiles the emulator and downloads a Postgres for it (about
10 MB, cached in your user cache directory), which takes a minute or two.
After that it starts in a few seconds and serves `http://127.0.0.1:8090`.
It keeps nothing when it stops unless you pass `-data <dir>`. Pass `-pg` to
use a Postgres of your own.

When it is ready it prints its URL and what the commands need that read the log
themselves, such as `flyerbase data history`. The log has another port at each
start, unless you give it one with `-nats`:

```sh
go run ./cmd/flyerbase-emulator -rules examples/quickstart/rules -types notes=Note -nats 127.0.0.1:4222
```

```text
http://127.0.0.1:8090
export FLYERBASE_NATS_URL=nats://127.0.0.1:4222
flyerbase commands also take: -project demo -env emulator
```

Copy the second line into the shell where you run such a command, and give the
command the flags of the third. The host of `-nats` can only be `127.0.0.1`,
`localhost` or `[::1]`, since the log lets in everybody who reaches it.

The rules in [`examples/quickstart/rules`](../examples/quickstart/rules) say
that a note belongs to its `owner`: only the owner may read, change or delete
it, and anyone may read a note with `shared: true`. `-types notes=Note`
tells the rules that documents in `notes` are `Note` entities. See
[rules](rules.md) to write your own, or [import Firestore
rules](rules-firestore.md).

## 2. Write and read with curl

The emulator trusts a token's claims without checking a signature, so a
token is just base64url JSON. Never expose the emulator to a network.

```sh
ALICE=$(printf '{"sub":"alice"}' | base64 | tr -d '=' | tr '/+' '_-')
curl -X POST localhost:8090/v1/documents/notes/n1 -H "Authorization: Bearer $ALICE" \
  -H 'Content-Type: application/json' -d '{"owner":"alice","text":"hello"}'
curl "localhost:8090/v1/documents/notes/n1?minVersion=1" -H "Authorization: Bearer $ALICE"
```

A note written for someone else, or read by someone else, gets
`403 {"error":"permission denied"}`. Every endpoint is in the [Data
API](data-api.md).

## 3. The Go SDK

```sh
go run ./examples/quickstart/go
```

[`examples/quickstart/go`](../examples/quickstart/go/main.go) writes a note
as alice, reads it back, lists her notes, shows bob being refused, and reads
it as bob once alice shares it. In your own module, `go get
github.com/ns-consult/flyerbase/sdk/go/flyerbase` ([Go SDK](sdk-go.md)).

## 4. The web SDK

The web SDK is not on npm yet, so build it from the repository:

```sh
(cd sdk/web && npm ci && npm run build)
cd examples/quickstart/web && npm install && npm start
```

[`examples/quickstart/web`](../examples/quickstart/web/app.mjs) writes,
queries and listens with `@flyerbase/web`. It runs in Node so there is no
bundler to set up; the same code runs in a browser.

## 5. An unchanged Firebase app

Start the emulator with its Firestore-compatible endpoint
([docs](firestore-api.md)):

```sh
go run ./cmd/flyerbase-emulator -rules examples/quickstart/rules -types notes=Note \
  -firestore 127.0.0.1:8091 -firestore-http 127.0.0.1:8092
```

Then run a Firebase app that uses only the Firebase JS SDK:

```sh
cd examples/quickstart/firebase && npm install && npm start
```

[`examples/quickstart/firebase`](../examples/quickstart/firebase/app.mjs)
calls `connectFirestoreEmulator(db, "127.0.0.1", 8091, {mockUserToken})`,
the same line you would use for Firebase's own emulator, and then plain
`setDoc`, `getDoc`, a query and `onSnapshot`. In a browser, point it at
port 8092. The endpoint is still being finished: see
[what works](firestore-api.md) and the [migration guide](migrating-from-firebase.md).

## Next

- Agents as users of the same data: [agents](agents.md).
- Sign-in, and functions that run on each write, a file or a task, with one command:
  [the whole stack on one machine](local-stack.md).
- For a coding agent: point it at
  [llms.txt](https://flyer-base.com/llms.txt), or give it
  [llms-full.txt](https://flyer-base.com/llms-full.txt), every guide in one
  file. Both are built from these docs.
- Upload files to the emulator: [files on your computer](storage.md#files-on-your-computer).
- Everything the emulator can do: `go run ./cmd/flyerbase-emulator -h`.
