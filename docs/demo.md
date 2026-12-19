# Flyer triage demo

The project's objective (#40) running end to end on a laptop: a person
uploads event flyers, agents read and check them, a function in another
language publishes them, and a rule holds anything doubtful for a person.
Everything is an event on the log, and each flyer's path from upload to
publish is one trace.

```sh
make dev-up     # kind cluster with Knative, NATS, CloudNativePG (about 4 minutes)
make demo       # installs the platform if needed, then runs the story below
```

`make demo` runs [`make e2e`](dev.md) first if the platform isn't installed
yet (that builds the TypeScript publisher from source with Buildpacks), then
installs the model gateway and the two agents with
[`hack/demo/values.yaml`](../hack/demo/values.yaml). CI runs it on every
change to the platform or the demo (`.github/workflows/e2e.yml`).

The same story runs in a browser at [demo.flyer-base.com](https://demo.flyer-base.com/),
on the GKE dev cluster ([`deploy/demo`](../deploy/demo/README.md)).

## The pieces

| Piece | What it is | Where |
|---|---|---|
| Storage API | Alice's upload becomes `object.v1.finalized` | [`internal/storage`](../internal/storage) |
| Extractor agent | Woken by the upload, acting for Alice (event delegation). Reads the image, writes one `events/{id}` document through a schema-checked tool | [`agents/extractor`](../examples/flyer-triage/agents/extractor) |
| Checker agent | Woken by the new document, acting as itself. Compares it with the calendar and sets `status` to `ok` or `flagged` | [`agents/checker`](../examples/flyer-triage/agents/checker), [`calendar.go`](../examples/flyer-triage/calendar.go) |
| Publisher | A TypeScript function, built from source. Publishes `ok` events, and flagged ones once approved | [`functions/publisher`](../examples/flyer-triage/functions/publisher) |
| Rules | Cedar: agents never exceed the user or their own grant; a flagged event needs a person's approval to publish; nobody approves their own event | [`rules`](../examples/flyer-triage/rules) |
| Model gateway | The agents' only way to a model. The demo's `vision` model is an offline stub | [`hack/demo/models/vision.yaml`](../hack/demo/models/vision.yaml) |

Agents run as Functions (an image, its program as the first arg, a trigger),
so the same controller, dispatcher and Knative revisions serve code and
agents. Each gets its own service account, which the Auth API maps to the
agent and its grant ([docs/auth-api.md](auth-api.md#config)).

## The story

1. **Two people sign in.** Alice and Carol sign in anonymously. An admin
   workload (a service account token exchanged at the Auth API) makes Carol
   an `approver` with `POST /v1/accounts:setClaims`, as Firebase's Admin SDK
   would.
2. **Alice uploads the Jazz Night flyer** to
   `uploads/flyers/{alice}/01-jazz-night.png`, starting a trace.
3. **The extractor reads it.** The dispatcher delivers the upload event; the
   agent exchanges the event for a token acting for Alice, fetches the
   image, asks the model, and creates `events/{id}` with title, start, end
   and venue. The platform sets `owner`, `status: pending` and `source`.
4. **The checker passes it.** It finds nothing else at The Blue Lantern that
   night and sets `status: ok`.
5. **The publisher publishes it**, setting `published` and `publishedAt`.
6. **Alice uploads a Poetry Slam flyer**: same venue, starting during Jazz
   Night. The checker flags it as a `venue-clash` with the Jazz Night event,
   and the rule `publish-flagged-needs-approval` holds it.
7. **Alice can't approve her own event** (403). **Carol can**: she writes
   `approvals/{id}`, which the Data API commits as `approval.v1.granted`.
   The publisher, woken by the approval, publishes the event under it.
8. **Each flyer is one trace**: the upload, the dispatcher's deliveries, both
   agents and their model calls, every Data API write, and the publish.

The script checks each step and fails with the services' logs if one
doesn't happen. A run in CI (stub model) printed:

```text
== Alice uploads the Jazz Night flyer
extracted:
  events/1d159741f12ba4367380: Jazz Night at The Blue Lantern, 2027-03-13T20:00 -> status ok, published 2026-12-18T17:01:00.855Z
checked:
  events/1d159741f12ba4367380: Jazz Night at The Blue Lantern, 2027-03-13T20:00 -> status ok, published 2026-12-18T17:01:00.855Z
published:
  events/1d159741f12ba4367380: Jazz Night at The Blue Lantern, 2027-03-13T20:00 -> status ok, published 2026-12-18T17:01:00.855Z

== Alice uploads a Poetry Slam flyer: same venue, same night
flagged:
  events/01ddccfc2b6efee4e5c3: Poetry Slam at The Blue Lantern, 2027-03-13T21:00 -> status flagged venue-clash
  venue-clash: "Jazz Night" is at The Blue Lantern at the same time (Sat 13 Mar 20:00)
  held: flagged events need an approval (rule publish-flagged-needs-approval)

== Alice can't approve it herself; Carol can
  alice: 403
  carol: 201, granted approvals/demo-1797613269
published:
  events/01ddccfc2b6efee4e5c3: Poetry Slam at The Blue Lantern, 2027-03-13T21:00 -> status flagged venue-clash, published 2026-12-18T17:01:09.291Z

== one trace from upload to publish
trace dbb5d0b423ad8c7f4323ebd936ca7845: flyerbase-agent-flyer-checker flyerbase-agent-flyer-extractor flyerbase-data flyerbase-dispatcher flyerbase-modelgw flyerbase-rules flyerbase-storage
trace a02880310f374854f8a669af1c80f7a9: flyerbase-agent-flyer-checker flyerbase-agent-flyer-extractor flyerbase-data flyerbase-dispatcher flyerbase-modelgw flyerbase-rules flyerbase-storage

== PASS
```

The whole chain takes a second or two, so the first flyer is usually
published by the time the script first looks.

## Looking around

While the cluster is up:

```sh
export KUBECONFIG=.dev/kubeconfig
kubectl -n fb-demo-dev get functions                      # agents and the publisher, ready, with their triggers
kubectl -n observability port-forward svc/jaeger 16686    # then open a trace at http://localhost:16686
kubectl -n fb-demo-dev logs -l serving.knative.dev/service=flyer-extractor -c function
```

## A real model

The stub answers from the golden set, so CI needs no key. To run against a
real model, put the provider's credentials in a Secret and point the demo
at the `vision` model in
[`examples/flyer-triage/models/vision.yaml`](../examples/flyer-triage/models/vision.yaml):

```sh
kubectl -n fb-demo-dev create secret generic model-keys --from-literal=GEMINI_API_KEY=...   # or Vertex AI: see docs/agents.md
DEMO_MODEL=live DEMO_MODEL_SECRET=model-keys make demo
```

Agents name only `vision`, so nothing else changes.
