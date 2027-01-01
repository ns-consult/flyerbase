# The whole stack on one machine

An app's end-to-end tests need more than the database: somebody signs in, a write wakes a
function, a file is uploaded, a task goes into a queue. `flyerbase-emulator` can run all of
it with one command and no cluster, on your computer or in a CI job.

```sh
flyerbase-emulator -rules rules -types notes=Note \
  -auth 127.0.0.1:8099 \
  -functions functions/ \
  -function 'on-note=cd functions/on-note && npm start' \
  -function on-file=./bin/on-file
```

`flyerbase-emulator` is in each [release](releasing.md) for Linux and macOS, and
`go build ./cmd/flyerbase-emulator` makes it from a clone. The command prints the addresses,
and then this line when every function answers:

```text
http://127.0.0.1:8090
export FLYERBASE_NATS_URL=nats://127.0.0.1:41873
flyerbase commands also take: -project demo -env emulator
export FLYERBASE_AUTH_URL=http://127.0.0.1:8099
ready: every function answers
```

The first address has documents, listeners, files, task queues and topics. Ctrl-C, or a `SIGTERM`,
ends the functions and all that they started, and removes every file, unless you gave a
directory with `-data`.

## Sign in

`-auth` starts the [Auth API](auth-api.md). It takes the same calls as on a cluster, and its
tokens expire and are checked. Because a test has no real identity provider, there is one
call more, which signs in whoever you name and makes them the first time:

```sh
curl localhost:8099/_emulator/signIn -H 'Content-Type: application/json' \
  -d '{"uid":"ana","email":"ana@example.com","roles":["editor"],"claims":{"plan":"pro"}}'
```

The answer has an `access_token` and a `refresh_token`. Only `uid` is needed. `email`,
`emailVerified` and `name` are what a provider would say. Roles and claims that you leave out
stay as they were.

What only a server may do needs a workload's token. `emulator-admin` is one with the role
`admin`:

```sh
ADMIN=$(curl -s localhost:8099/_emulator/signIn -H 'Content-Type: application/json' \
  -d '{"workload":"emulator-admin"}' | jq -r .access_token)
curl localhost:8099/v1/accounts:setClaims -H "Authorization: Bearer $ADMIN" \
  -H 'Content-Type: application/json' -d '{"uid":"ana","roles":["admin"]}'
```

A changed role or a disabled account counts within a second or so for documents, listeners,
files and queues, also with a token from before. `-auth-config FILE` takes the configuration
of `flyerbase-auth`, for passwords, email links, phone codes, hooks, workloads and agents.

Tokens without a signature go on working beside these, for tests of rules alone. So never
let anybody else reach the emulator: whoever can is whoever they say they are.

## Functions

`-functions` takes the same `Function` files as a cluster, and `-function` says where each one
is: a command that the emulator starts, or the address of one that runs already, such as
`on-note=http://127.0.0.1:9000`. A function that you don't name is left out. Triggers for
documents, files, queues, schedules, topics and, with `-auth`, users work with the filters, tries, order
and limits of their file, since the [dispatcher](functions.md) is the same.

A command runs in a shell. Its program must listen at the port in `$PORT`. It gets the plain
settings under `env` in its file, the names that a cluster sets (`FLYERBASE_PROJECT`,
`FLYERBASE_ENV`, `FLYERBASE_FUNCTION`), and the emulator's own addresses. With `-auth` it also
gets a token of its own to exchange, so it acts under its own name, or for the user of the
event, as on a cluster. A setting that a secret or a ConfigMap has on a cluster isn't there:
export it before you start the emulator, which tells you which ones are missing.

What a function prints comes out on standard error behind its name. If it ends before it
listens, the emulator ends too and says so.

A Firebase functions codebase needs no `Function` files for this: the bridge kit
[starts all of it](../migrate/firebase-bridge/README.md#try-a-whole-codebase-on-your-computer) beside the emulator.

## In CI, and several at once

Give `127.0.0.1:0` as an address to get a free port, and read it from what is printed. Each
stack has its own data, so many can run beside each other:

```sh
flyerbase-emulator -addr 127.0.0.1:0 -auth 127.0.0.1:0 …
```

The emulator runs a Postgres of its own, which it downloads the first time (about 10 MB) into
`~/.cache/flyerbase/embedded-postgres`. Keep that directory between CI runs. Postgres refuses
to run as root. `-pg URL` takes yours instead, and stacks can share it.

## What it takes

On a hosted runner of GitHub, held to two CPUs, a stack with four small functions in Go was
ready after 2.3 seconds and took 129 MB at most, its Postgres and the functions included
(December 2026). The first start also downloads Postgres. A function in TypeScript takes about
35 MB more than one in Go, and `npm start` as much again: `node dist/index.js` does without.

Each pull request runs two such stacks at once. They sign people in, write documents, upload a
file, enqueue a task and publish a message. The check fails if a stack needs more than 60
seconds until it is ready or 256 MB, or if it leaves a process or a file behind.

[`test/localstack`](../test/localstack/stack_test.go) is that test, and a start for your own.

## What differs from a cluster

- All services are one process, with one copy of each, one NATS server and no TLS. Nothing
  here says how your app does under load, or while a part of it is down.
- Each function is one process on your computer. It isn't scaled, also not to zero, and its
  limits for memory and CPU don't count. It is not started again if it ends, or when its code
  changes.
- There is no edge before it: no public address for a function, no limits for each caller.
- [Jobs](jobs.md) don't run. A function can have a trigger on one, which never fires.
- Hosting, messaging, sharing between projects, rollouts, the archive, erasure and agents'
  model calls aren't there.
- To test an install itself, use the [development cluster](dev.md) or the
  [minimal profile](install-minimal.md).
