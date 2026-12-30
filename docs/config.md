# Config API: flag sets

Flyerbase's counterpart of Firebase Remote Config (issue #143). A flag set is
a [flagd](https://flagd.dev) flag definition document: flags with variants, a
default variant, and optional JSON Logic targeting. flagd evaluates them, and
clients read them through OpenFeature SDKs. Code is in
[`internal/config`](../internal/config).

```json
{
  "$schema": "https://flagd.dev/schema/v0/flags.json",
  "flags": {
    "new-checkout": {
      "state": "ENABLED",
      "variants": {"on": true, "off": false},
      "defaultVariant": "off",
      "targeting": {"if": [{"$ref": "staff"}, "on", "off"]}
    }
  },
  "$evaluators": {"staff": {"ends_with": [{"var": "email"}, "@example.com"]}}
}
```

## Revisions and events

Each publish of a set is a revision:

- The flag set is checked first. Every flag needs `state` `ENABLED` or
  `DISABLED`, at least one variant, and a `defaultVariant` that is one of
  them. Unknown fields are refused, so a typo such as `defaultVarient` fails
  here, not silently in flagd.
- The revision is a hash of the set in canonical JSON, so reformatting or
  reordering keys does not make a new revision. Publishing the current
  revision again does nothing.
- A revision is a `dev.flyerbase.config.v1.updated` event on the env's stream
  `FB_{P}_{E}_CONFIG`, subject `fb.{p}.{e}.config.{set}`. Its data is
  `{set, revision, previousRevision, changed, flags}`, plus `rolledBackTo` for a
  rollback. `changed` lists the flag keys that differ, and `$evaluators` or
  `metadata` when those changed.
- The subject's last message is the current set, and the stream keeps the
  last 100 revisions of each set as history.
- Two publishes based on the same revision can't both land: the second gets a
  conflict (each publish expects the subject's last sequence), and the CLI
  says to read the set again.

## CLI

```sh
flyerbase config check flags.json            # or - for stdin; checks locally without NATS
flyerbase config publish web flags.json      # or - for stdin
flyerbase config publish web flags.json -dry-run   # shows what that would change
flyerbase config get web
flyerbase config history web
flyerbase config rollback web 3f9c2a1b7d04   # republishes it as a new revision
flyerbase config import template.json        # prints a Remote Config template as a flag set
```

All commands but `import` and `check`, which need no NATS, take `-nats`, `-project`,
`-env` and `-json` (`check` also takes `-json`).

### Checking a file of flags before publishing

`flyerbase config check flags.json` (or `-` for stdin) inspects a flag set locally
without talking to any server. It reports every mistake `publish` would refuse
(unknown fields, wrong types, invalid flag names, bad `state`, missing variants, or a
`defaultVariant` that isn't a variant), and also checks each flag's `targeting`:

- **Targeting outcomes.** Every literal outcome of `targeting` — directly, in `if`
  branches, in `fractional` shares, or through shared `$evaluators` rules — must be one
  of the flag's variants (`true` and `false` match those variant names; `null` means the
  flag's default and is always allowed).
- **Shared rules (`$ref`).** A `$ref` to a shared rule missing from `$evaluators`, or a
  shared rule that leads back to itself, is a mistake anywhere in `targeting`.
- **Computed outcomes.** When a targeting outcome is computed by an operation (such as
  `var` or `cat`) rather than a literal, the command prints a line saying it `can't tell`
  instead of raising a false alarm.

Without mistakes it prints how many flags are fine and exits 0; with any mistake it
exits with an error. With `-json` it prints one JSON object with `flags`, `mistakes` and
`cantTell` (each entry carrying `flag` and `text`).

### What a change does, before you publish it

With `-dry-run`, `publish` compares the file with the newest revision, prints the
difference and publishes nothing:

```text
web compared with revision 3f9c2a1b7d04:
new flag: banner
gone flag: summer-sale
changed flag: page-size
  variant "many"
    - 50
    + 80
changed condition: "staff"
  - {"var":"staff"}
  + {"in":["staff",{"var":"flyerbase.roles"}]}
  used by: banner, new-checkout
Nothing was published.
```

- After `-` is what is published, after `+` what the file has. A side that has nothing
  there has no line. Values are JSON as `publish` would store them.
- A shared condition (`$evaluators`) that changed is there with every flag of the file
  that uses it, also through another condition. The set's own metadata and `$schema` come
  last.
- Where `publish` would make no new revision, it says `no change`: the layout, the order
  of keys, and 1 or 1.0 make no difference.
- It succeeds whether there are differences or not. A file that `publish` would refuse is
  refused in the same words. It takes no `-json`.

### How two revisions differ

One revision shows what a rollback to it would change, so it goes from the revision that is
published now to that earlier one:

```sh
flyerbase config diff web 3f9c2a1b7d04
```

Two revisions show what changed from the first to the second, whichever of them is older:

```sh
flyerbase config diff web 3f9c2a1b7d04 8b1e44c0aa17
```

The lines are those of `-dry-run`:

```text
web revision 3f9c2a1b7d04 compared with revision 8b1e44c0aa17:
gone flag: banner
changed flag: page-size
  variant "many"
    - 80
    + 50
```

- If both are the same, it says `no change`. It succeeds whether there are differences or not,
  and never publishes anything.
- A set or a revision that was never published, or a revision that is no longer kept, is an
  error that names it. Give a revision's whole name, as `config history` has it.
- With `-json` it prints one JSON object: `set`, the revisions `from` and `to`, the names in
  `newFlags` and `goneFlags`, `changedFlags` (each with its `name` and `changes`),
  `changedConditions` (each with `name`, `from`, `to` and `usedBy`), and `otherChanges` for the
  set's own `metadata` and `$schema`. A change has a `field`, for a variant its `name` too, and
  the values before and after, `from` and `to`. A side that has nothing there has no value, which
  isn't the same as `null`.

## Publishing from CI

A CI job needs no key for NATS. It can publish through the environment's API with a
[credential that can only deploy](auth-api.md#a-credential-that-can-only-deploy), which it
gets with its own identity token. In the chart's values, set `config.deployApi: true` and
name what the job may publish:

```json
{"name": "flags-production", "issuer": "https://token.actions.githubusercontent.com",
 "subject": "repo:acme/app:environment:production", "allow": ["config:web"]}
```

`config:web` is that one set, `config:web-*` those whose names start so, `config:*` all of
them. In GitHub Actions:

```yaml
permissions:
  id-token: write
steps:
  - run: flyerbase config publish web flags.json -url https://api.example.com -project acme -env prod
```

- `publish` (also with `-dry-run`), `get`, `history`, `diff` and `rollback` all work with
  `-url`. Other CI services give their token in `-job-token-file` or
  `$FLYERBASE_JOB_TOKEN`.
- The credential also lets the job read the set, with its targeting rules. It
  can't publish or read another set, or anything else in the environment.
- The event of such a revision has `authtype` `operator`, the credential's name as `authid`
  and the job's run as `operator`. `flyerbase config history` shows the credential.
- The Auth API is taken to be at `{-url}/auth`. Name another with `-auth-url`.

The requests, each with `Authorization: Bearer {deploy token}`:

| Request | Answer |
|---|---|
| `GET /v1/flags/{set}` | The current revision, with its `flags`, `time` and `by` |
| `GET /v1/flags/{set}/history` | The kept revisions, oldest first |
| `GET /v1/flags/{set}/diff?revision=R` | What a rollback to R would change. With a second `revision`, what changes from the first to it |
| `POST /v1/flags/{set}/compare`, a flag set | `{"text"}`: what publishing it would change |
| `POST /v1/flags/{set}/publish`, a flag set | `{"revision"}`: the new revision, or null if nothing changes |
| `POST /v1/flags/{set}/rollback`, `{"revision"}` | The same |

An error has `error` and `message`: 400 `invalid`, 401 `unauthenticated`, 403 `forbidden`,
404 `not_found`, 409 `conflict` if somebody else published in between, 413 `too_large` above 1 MiB.

## Importing from Remote Config

`flyerbase config import` turns a Firebase Remote Config template into a flag set. It
publishes nothing, so you can look at the flags first:

```sh
firebase remoteconfig:get -o template.json
flyerbase config import template.json > flags.json
flyerbase config publish web flags.json
```

- **Parameters.** Each one, in a group or not, becomes a flag with its name, type and
  default value. Its variants are `default` and one for each condition that gives it a
  value, named after the condition. (flagd doesn't find a variant with `&`, `<`, `>`, a
  quote or a backslash in its name, so these become `_`.) A parameter that leaves its
  default to the app gets no `defaultVariant`, and flagd answers without a value. Its
  variant `unused`, if there is no other, is there because each flag needs one.
- **Percentages.** A condition on random percentages alone becomes targeting: `percent` or
  `percent('seed')` with `<= N`, `> N` or `between A and B`, and several of these with `&&`
  between them. It takes in the same share of the users, down to a millionth of a percent,
  and the same ones in every flag. They are other users than in Firebase, where the draw
  goes by the app installation: here it goes by the `targetingKey`
  ([Serving flags](#serving-flags)).
- **Order.** Where several conditions apply to a user, the first one in the template wins,
  as in Firebase.
- **What has no counterpart.** flagd knows nothing of the device, the app version, an
  audience or the date, so other conditions are left out. The same goes for a value that
  Firebase works out for each user (a personalization or a rollout), and for the app's own
  default under a condition if the parameter has another one. The error output has a line
  for each such condition, with the parameters that go without its value. You can write
  targeting for them by hand, by what your app puts in the evaluation context or by the
  caller's [roles](#serving-flags).
- **JSON.** A list as a value works over OFREP, but flagd's schema knows only objects, so
  flagd logs a warning. A parameter with values of two types, such as a list and an object,
  is an error.

Descriptions, groups and colors stay behind.

## Serving flags

`flyerbase-config` runs beside flagd (v0.19) in one pod:

- It keeps the current revision of every set from the config stream and
  serves it at `GET /v1/sets/{set}` on a loopback port (`-sync-addr`, default
  `127.0.0.1:8090`), with the revision as the ETag. flagd polls it as an
  `http` source:

  ```sh
  flagd start --sources '[{"uri":"http://127.0.0.1:8090/v1/sets/web","provider":"http","interval":5}]'
  ```

- On `-addr` it serves the OpenFeature Remote Evaluation Protocol (OFREP),
  `POST /ofrep/v1/evaluate/flags/{key}` and `POST /ofrep/v1/evaluate/flags`,
  and proxies it to flagd's OFREP port (`-flagd`, default
  `http://127.0.0.1:8016`). Clients use any OpenFeature OFREP provider.

Before forwarding, it verifies the bearer token like the other APIs and sets
the evaluation context:

| Caller | `targetingKey` | `flyerbase` |
|---|---|---|
| Signed in (user, agent, workload) | the uid, whatever the client sent | `{authType, uid, roles, onBehalfOf?}` |
| Guest | as the client sent it, so percentage rollouts stay sticky per device | `{authType: "unauthenticated"}` |

A `flyerbase` value the client sends is always replaced, so targeting can
trust it:

```json
{"if": [{"in": ["beta", {"var": "flyerbase.roles"}]}, "on", "off"]}
```

A bad token gets 401. Credentials are not forwarded to flagd. `TestWithFlagd` in
`internal/config` runs this against a real flagd when `FLYERBASE_TEST_FLAGD`
names its binary.

## Deploying

The env chart runs both containers in the `flyerbase-config` Deployment
(`config.enabled`, on by default). flagd polls each set in `config.sets`
(default `[web]`) every `config.pollInterval` seconds. A set that hasn't been
published yet is served as `{"flags": {}}`, because flagd exits when a source
fails. The edge routes `/ofrep/` to it, with the same token check as the other
APIs, and `/v1/flags/` to its [deploy API](#publishing-from-ci) if that is on. The e2e test publishes a set targeted at its user and checks that the
user gets the flag and a guest claiming that uid doesn't.

## Functions on flag changes

A Function with `trigger.config` runs on each new revision of a set, like
Firebase's `onConfigUpdated`:

```yaml
spec:
  trigger:
    config:
      set: web        # empty: every set
```

It compiles to stream `FB_{P}_{E}_CONFIG` and filter
`fb.{p}.{e}.config.{set}` (`config.*` for every set), with type
`config.v1.updated`. The function gets the event data above
(`{set, revision, previousRevision, changed, flags, rolledBackTo?}`), so it can
act on the keys in `changed` without fetching anything. The dispatcher creates
the stream if it is missing, so a trigger works before the first publish.

## Reading flags in the browser

The [web SDK](../sdk/web/README.md#remote-config) reads flags over OFREP's
bulk endpoint with the token the client already holds, like Firebase's
`getValue` and `onConfigUpdate`:

```ts
const rc = db.remoteConfig({ context: { targetingKey: deviceId } });
await rc.fetchAndActivate();
rc.getBoolean("banner", false);
rc.onUpdate(({ changed }) => rerender(changed));
```

Any OpenFeature OFREP web provider works too: point it at `{url}/ofrep/` and
send the bearer token in its headers.
