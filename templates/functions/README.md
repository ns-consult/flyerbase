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

Build the image with the template's `Dockerfile` (or, once #56 lands, let
Buildpacks build it from source), push it, and apply a `Function`:

```yaml
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: on-new-event
  namespace: fb-demo-dev
spec:
  image: ghcr.io/acme/on-new-event@sha256:...
  trigger:
    document:
      path: events/{id}
      events: [created]
```
