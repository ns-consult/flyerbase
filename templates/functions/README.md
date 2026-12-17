# Function templates

Starting points for event functions in Go, Python and TypeScript. Each is a
plain HTTP server that receives CloudEvents 1.0 in binary mode, with a
`handle` function to replace and a test that posts an event the way the
dispatcher does. None knows about NATS or Knative; see the
[function contract](../../docs/functions.md).

| Template | Handler | Test | SDK |
|---|---|---|---|
| [`go`](go) | `handle` in `main.go` | `go test ./...` | `cloudevents/sdk-go` v2 |
| [`python`](python) | `handle` in `main.py` | `python -m unittest` | `cloudevents` 2.x (`cloudevents.core.bindings.http`) |
| [`typescript`](typescript) | `handle` in `src/handler.ts` | `npm test` | `cloudevents` 10 |

In each one:

- returning normally acknowledges the event (204);
- signalling rejection (`cehttp.NewResult(400, ...)` in Go, `raise Rejected` in
  Python, `throw new Rejected` in TypeScript) dead-letters it;
- any other error is a 500, so the dispatcher retries with backoff;
- logs are JSON lines with the project, env and function from
  `FLYERBASE_PROJECT`, `FLYERBASE_ENV` and `FLYERBASE_FUNCTION`.

Delivery is at least once: make `handle` safe to repeat for the same event id.
To write back, call the Data API with the function's own identity rather than
returning data.

## Deploy

Point a `Function` at the source and the controller builds it with Cloud
Native Buildpacks, no Dockerfile needed ([functions guide](../../docs/functions.md#from-source)):

```yaml
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: on-new-event
  namespace: fb-demo-dev
spec:
  source:
    git: https://github.com/acme/functions
    revision: 3f2c1e0          # a commit; change it to build again
    path: on-new-event
    env:                       # TypeScript only: compile before start
      - name: BP_NODE_RUN_SCRIPTS
        value: build
  trigger:
    document:
      path: events/{id}
      events: [created]
```

| Template | What the buildpacks need |
|---|---|
| Go | `go.mod` at the root of `path` |
| Python | `requirements.txt` and the `Procfile` (`web: python main.py`) |
| TypeScript | `package.json` with `build` and `start` scripts, and `BP_NODE_RUN_SCRIPTS=build` |

Or build the image yourself with the template's `Dockerfile`, push it, and
set `spec.image` (ideally pinned by digest) instead of `spec.source`.
