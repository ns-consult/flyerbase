# demo

The flyer triage demo (#39), hosted on the GKE dev cluster at
[demo.flyer-base.com](https://demo.flyer-base.com/). It plays the same story
as `make demo` ([guide](../../docs/demo.md)) in a browser: a visitor is Alice,
an anonymous user who uploads flyers; the extractor agent writes an event, the
checker agent compares it with the calendar, and the publisher function
publishes what passed. A flagged flyer waits until Carol, an approver, grants
it. The agents run on Gemini (`gemini-3.8-flash` on Vertex AI, keyless: the
gateway's service account `fb-demo-dev/modelgw` has `roles/aiplatform.user`).
Visitors pick from the ten golden flyers or upload their own: the page
shrinks it to a JPEG (1600 px at most) and the host passes on at most
`-own-uploads-per-minute` (default 10) of those across all visitors, since
each one costs a model call. The sweeper deletes events, not the uploaded
images.

Argo CD installs it as the `demo` Application ([`deploy/argocd/demo.yaml`](../argocd/demo.yaml))
into `fb-demo-dev`, from two sources:

| Source | What |
|---|---|
| [`flyerbase-env`](../charts/flyerbase-env) with [`values.yaml`](values.yaml) and [`values-generated.yaml`](values-generated.yaml) | Data API, rules, Storage API, dispatcher, model gateway, Postgres, and both agents |
| This folder's [`kustomization.yaml`](kustomization.yaml) | SeaweedFS as the object store, the publisher Functions, the demo's host, and GoatCounter, which counts flyer-base.com's visitors ([docs](../../docs/console.md#website-visitors)) |

Users and agents sign in at the cluster's Auth API, which lists the agents,
the publisher and the demo host in
[`deploy/identity/auth-config.json`](../identity/auth-config.json).

## The host

[`examples/flyer-triage/cmd/flyer-demo`](../../examples/flyer-triage/cmd/flyer-demo)
serves the page and a narrow proxy: browsers reach only the Data API's query,
`events` and `approvals` routes and flyer uploads to the Storage API. Rules
check everything the visitor does. The host signs in as the workload
`demo-host` to make Carol an approver, and to delete events 15 minutes after it
first sees them ([`05-demo-host.cedar`](../../examples/flyer-triage/rules/hosted/05-demo-host.cedar)): the
checker compares each event with the whole calendar, so old runs would clash
with new ones.

## Images and generated values

- `.github/workflows/images.yml` pins the platform services' digests in
  `values.yaml`.
- `.github/workflows/demo-images.yml` builds `flyer-triage`
  ([`Dockerfile`](Dockerfile)) and `flyer-publisher` and pins both here.
- `values-generated.yaml` holds the rules and the model. After changing the
  example's rules, model or agents, run
  `go test ./examples/flyer-triage -run TestHostedDemo -update`; the test also
  checks the agent revisions in the Auth API's config.

DNS: `demo.flyer-base.com` is an A record to the Kourier load balancer, like
the site's other hosts.
