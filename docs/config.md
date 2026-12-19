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

## Next

flagd in the env chart serving the published sets, with the OpenFeature
Remote Evaluation Protocol (OFREP) behind the edge and targeting context taken
from the verified token, then `trigger.config` on Functions (like
`onConfigUpdated`) and the web SDK on the OpenFeature web provider.
