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
flyerbase config publish web flags.json      # or - for stdin
flyerbase config get web
flyerbase config history web
flyerbase config rollback web 3f9c2a1b7d04   # republishes it as a new revision
```

All commands take `-nats`, `-project`, `-env` and `-json`.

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
APIs. The e2e test publishes a set targeted at its user and checks that the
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
