# Flyer triage demo

The project's objective (#40): a person uploads an event flyer, an
**extractor agent** reads it and writes an event document, a **checker
agent** flags calendar conflicts, and a **publisher function** posts what is
approved. A Cedar rule makes anything flagged wait for a person.

| Piece | Where | Issue |
|---|---|---|
| Rules: agents never exceed the user or their own grant; flagged events need approval | [`rules/`](rules/) | #32, #37 |
| Model binding | [`models/vision.yaml`](models/vision.yaml) | #33 |
| Extractor agent | [`agents/extractor/`](agents/extractor/) | #34 |
| Golden set: ten flyers and what to read off each | [`golden/`](golden/) | #34 |
| Publisher: plain code in TypeScript, publishes what passed or was approved | [`functions/publisher/`](functions/publisher/) | #36 |

The runtime, gateway and delegation are described in
[docs/agents.md](../../docs/agents.md).

## Extractor

Triggered by `object.v1.finalized` under `uploads/flyers/{uid}/`, acting
on behalf of the uploader. It sees the image, and may call one tool:
`data.create` on `events`, with a JSON Schema the write must match. The
platform, not the model, sets `owner` (the uploader), `status` (`pending`)
and `source` (the object). Fields it cannot read confidently go in
`lowConfidence`; a relative date like "next Friday" is null and flagged,
never guessed.

Register it with the Auth API so event delegation will act for uploaders:

```json
{
  "agents": [
    {
      "name": "flyer-extractor",
      "revision": "<flyerbase-agent revision agents/extractor/agent.yaml>",
      "workload": "system:serviceaccount:flyers:extractor",
      "scopes": ["flyers:read", "events:write"],
      "triggers": ["dev.flyerbase.object.v1.finalized"]
    }
  ],
  "eventStreams": ["FB_DEMO_DEV_STORAGE"]
}
```

## Tests

```sh
go test ./examples/flyer-triage/...                        # rules, golden set, extractor with a scripted model
FLYERBASE_TEST_PG=postgres://... go test ./examples/...     # also the real Data API path
ANTHROPIC_API_KEY=... go test -run Live ./examples/...      # the golden set against the real model
```

The live run needs at least 8 of 10 flyers exactly right. Flyers are drawn
from `golden/cases.json` by `golden/make_flyers.py`, so the image and the
expected answer cannot drift apart.
