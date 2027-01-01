# Edge

Every request from outside the cluster enters through
[Envoy Gateway](https://gateway.envoyproxy.io/) on the Gateway API. The
manifests are in [`deploy/gateway`](../deploy/gateway); `make dev-up` installs
Envoy Gateway and applies them, and `hack/check-edge.sh` validates them in CI.

## Layout

- `deploy/gateway/` is cluster-wide: the `flyerbase` GatewayClass, and one
  Gateway `edge` in `flyerbase-edge` with connection limits. Only namespaces
  labelled `flyerbase.dev/edge: enabled` can attach routes to it.
- [`deploy/charts/flyerbase-env/edge/`](../deploy/charts/flyerbase-env/edge) has
  the routes, the token policy and the limits of one environment. The chart fills
  in its hosts and issuer when `edge.enabled` is set
  ([below](#your-own-domains)).
- `deploy/gateway/env/` uses the same files as they are, for project `demo`, env
  `dev`, in namespace `fb-demo-dev` on host `demo-dev.flyerbase.localhost`,
  without TLS.

| Route | Path | Backend | Token |
|---|---|---|---|
| `auth` | `/auth/...`, served as `/...` | `flyerbase-auth:8080` | none, it issues them |
| `data` | `/v1/documents/...`, `/v1/query`, `/v1/aggregate`, `/v1/search`, `/v1/batch`, `/v1/transactions/commit`, `/v1/queues/...`, `/v1/topics/...`, `/v1/jobs/...`, `/v1/functions/...` ([logs](observability.md#reading-them-without-a-way-into-the-cluster)), `/v1/diagnose` ([tools](observability.md#finding-out-why-something-is-stuck)) | `flyerbase-data:8080` | verified when present |
| `storage` | `/v1/buckets/...` | `flyerbase-storage:8080` | verified when present |
| `config` | `/ofrep/...` | `flyerbase-config:8080` | verified when present |
| `messaging` | `/v1/messaging/...` | `flyerbase-messaging:8080` | verified when present |
| `firestore` (GRPCRoute) | each `google.firestore.v1.Firestore` method | `flyerbase-firestore:8091` | verified when present |
| `firestore-web` | `/v1/projects/...`, `/google.firestore.v1.Firestore/{Listen,Write}/channel` | `flyerbase-firestore:8092` | verified when present |
| `hosting` | every path on the site hosts and `*.sites.{env host}` | `flyerbase-hosting:8080` | none, sites are public |
| `deploy` | `/v1/sites/...`, with `hosting.deployApi` | `flyerbase-hosting:8081` | the service checks it: a [deploy token](hosting.md#deploying-from-ci) |
| `flags` | `/v1/flags/...`, with `config.deployApi` | `flyerbase-config:8081` | the service checks it: a [deploy token](config.md#publishing-from-ci) |
| `function-{name}` | `/functions/{name}`, `/functions/{name}/...`, served as `/...`, and the same under its [`http.name`](functions.md#public-functions) | the Function's Knative Service | verified when present |

The Data API's `/v1/collections`, `/v1/missing` and `GET /v1/transactions` have no route:
only the Firestore endpoint asks for them, inside the environment. The front of
[apps without Helm](projects.md#apps-without-helm) does lead to `/v1/collections`, for a console's Data page. The
service answers it to operators, workloads and admins only.

The last one is there for each [public Function](functions.md#public-functions). The
Function controller makes it, with the function's own timeout and limits, from what
the ConfigMap `flyerbase-edge` says about the environment. The chart writes that too.

## Your own domains

Name an environment's hosts in its values. The chart then makes the HTTPS
listeners, the certificates, a redirect from plain HTTP, the routes, the token
checks and the limits:

```yaml
edge:
  enabled: true
  apiHost: api.example.com
  tls:
    issuer:
      name: letsencrypt-edge
auth:
  deploy: true                             # or the issuer of an Auth API elsewhere
  issuer: https://api.example.com/auth
  jwks: http://flyerbase-auth:8080/.well-known/jwks.json
hosting:
  enabled: true
  hosts:
    www.example.com: www/live
```

- **Every host has a listener and a certificate of its own.** To add a domain to a
  site that is live, add a line to `hosting.hosts` and point its DNS at the
  gateway. The hosts that are there already are served all the time, also while the
  new one waits for its certificate.
- **Certificates** come from [cert-manager](https://cert-manager.io/), which
  renews them by itself. For one that you have already, name its Secret:
  `edge.tls.secrets: {www.example.com: my-tls}`.
- **Plain HTTP** is answered with a 301 to the same address over HTTPS.
- **Only services that run** get a route. Without `auth.deploy` there is none for
  `/auth`, and the tokens of `auth.issuer` are checked with the keys at
  `auth.jwks`.
- The namespace needs the label `flyerbase.dev/edge=enabled`. An environment can
  have 64 hosts.

### Install the edge

On a cluster with the Argo CD tree, move the two files of
[`deploy/argocd/edge`](../deploy/argocd/edge) up into `deploy/argocd`. They
install Envoy Gateway, the Gateway and an issuer for Let's Encrypt
([`deploy/edge`](../deploy/edge)). They are apart because the Gateway asks the
cloud for a load balancer, which costs money.

By hand:

```sh
helm install eg oci://docker.io/envoyproxy/gateway-helm --version v1.10.1 \
  -n envoy-gateway-system --create-namespace --wait \
  --set config.envoyGateway.extensionApis.enableBackend=true
kubectl apply -k deploy/edge
```

`enableBackend` is for [public Functions](functions.md#public-functions). Knative gives a
function an address by name only, and a route leads there through Envoy Gateway's
`Backend`. Whoever may create a `Backend` in an environment's namespace can have the
gateway send requests to any address that it reaches, so give that right to no one who
shouldn't have it. Leave the setting out if no function is public.

A cloud may install resource kinds of the Gateway API of its own, as GKE does when
its Gateway controller is on. They must have `ListenerSet` (Gateway API 1.5 or
later), or turn them off and let Envoy Gateway's chart bring them.

Both ways, turn on cert-manager's support for the Gateway API once Envoy Gateway
is there, since cert-manager doesn't start without its resource kinds. These are
values of cert-manager's Helm chart:

```yaml
config:
  apiVersion: controller.config.cert-manager.io/v1alpha1
  kind: ControllerConfiguration
  gatewayAPI:
    enabled: true
```

Then point the DNS of each host at the address of the Gateway:

```sh
kubectl -n flyerbase-edge get gateway edge -o jsonpath='{.status.addresses[*].value}'
```

### A preview domain

`hosting.previewDomain: preview.example.com` serves every channel at
`{site}--{channel}.preview.example.com` with one wildcard certificate. Let's
Encrypt gives those only to an issuer that can write to your DNS zone, so name
one in `edge.tls.wildcardIssuer`. For Google Cloud DNS, for example:

```yaml
apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata:
  name: letsencrypt-dns
spec:
  acme:
    server: https://acme-v02.api.letsencrypt.org/directory
    privateKeySecretRef:
      name: letsencrypt-dns-account
    solvers:
      - dns01:
          cloudDNS:
            project: my-project
```

cert-manager has the same for
[other DNS providers](https://cert-manager.io/docs/configuration/acme/dns01/).

## Tokens

The Auth API (issue #16) issues ES256 access tokens. Its issuer is the public
URL of the `auth` route, `http://{host}/auth`, so its JWKS is at
`/auth/.well-known/jwks.json` for clients and at
`http://flyerbase-auth.{namespace}.svc.cluster.local:8080/.well-known/jwks.json`
inside the cluster.

The `api-jwt` SecurityPolicy checks, at the edge, on every route with a token in the table above:

- the signature, against the JWKS (cached for five minutes);
- `iss` equals the issuer;
- `aud` contains `fb-{project}-{env}`, so a token for another env, or a
  refresh token (audience `{issuer}#refresh`), is rejected;
- `exp`.

A request with no token passes as unauthenticated (`optional: true`), because
the rules decide what unauthenticated callers may do, as Firebase security rules
do. A request with a bad token gets 401.

An app that keeps Firebase Auth sends Firebase ID tokens instead. The optional
kustomize component `deploy/gateway/firebase` adds a second provider to
`api-jwt` for one Firebase project (issuer
`https://securetoken.google.com/{project id}`, audience the project id, keys
from Google). Envoy accepts a token that either provider verifies. Set the
project id in the component, and run the Data API and realtime with
`-firebase-project` to match, since they verify the token again (see
[Auth API](auth-api.md#calling-services-with-firebase-id-tokens)). Envoy doesn't look at
the tenant of Google's Identity Platform. The services do, with
[`-firebase-tenants`](auth-api.md#people-in-a-tenant).

### Why services verify again

Envoy Gateway forwards the verified `Authorization` header unchanged. It has no
setting to forward the whole payload as a header, and it can only copy scalar
claims, so `roles` (a list) could not travel that way. The Data API and the
Storage API therefore verify the same token themselves with `internal/authn`
(through `internal/caller`), which costs one ECDSA verification per request
and a cached JWKS. Nothing behind the gateway trusts
a header that a caller could set, and a pod reached from inside the cluster
without the gateway is no easier to fool.

Every route also removes any inbound `X-Jwt-Payload` header. Services read it
only when started with `-trust-payload-header`, which is for tests and local
runs.

## Limits

- `ClientTrafficPolicy edge`: 1 MiB buffer per connection and a 30 s limit to
  receive a request.
- `BackendTrafficPolicy data-limits`: a 15 s request timeout, and retries only
  when the request never reached the service (connect failure or refused
  stream), so a write is never sent twice.
- `BackendTrafficPolicy storage-limits`: a 120 s timeout on the Storage API
  route, with the same retry rule.
- `BackendTrafficPolicy firestore-limits`: no request timeout on the Firestore
  routes (Listen and Write streams stay open), a 5 minute idle timeout, and the
  same retry rule.
- `BackendTrafficPolicy hosting-limits`: up to 10 minutes for a request, which is
  the longest that a [function behind a site](functions.md#timeouts) may take
  (`edge.functionTimeout` in the chart's values), and the same retry rule.
- `BackendTrafficPolicy deploy-limits`: a 5 minute timeout, and the same retry rule.
- `BackendTrafficPolicy flags-limits`: a 30 second timeout, and the same retry rule.
- `BackendTrafficPolicy function-{name}`: the timeout of that
  [public Function](functions.md#public-functions) and 5 seconds more, so that the
  function's own limit ends a request, and the same retry rule.

Envoy can send a request to another replica only while it has all of it, and over HTTP/2 it
keeps 64 KiB of one, whatever the connection's buffer. When more arrives just before the retry,
the caller gets a `503` with "the request reached no server, so it can be sent again", on every
route with a retry. Firestore's gRPC says `UNAVAILABLE`, and Firebase's server SDKs send the commit
again by themselves. A `507` is a service's own: its storage is full.

### Requests per client

One client can't use up a route. Each route has these limits, in requests per
second for each Envoy replica
([`traffic.yaml`](../deploy/charts/flyerbase-env/edge/traffic.yaml)):

| Route | Each caller with a token | Each address without one | All callers together | Everyone without a token together |
|---|---|---|---|---|
| `data` | 300 | 100 | 1000 | 500 |
| `firestore`, `firestore-web` | 300 | 200 | 1000 | 1000 |
| `config` | 100 | 100 | 1000 | 500 |
| `storage` | 30 | 20 | 100 | 50 |
| `realtime` (new listeners) | 20 | 20 | 200 | 100 |
| `messaging` | 20 | 20 | 200 | 100 |
| each public Function | 100 | 100 | 1000 | 500 |
| `auth` | | 20 | | 500 |
| `hosting` | | 300 | | 1000 |
| `deploy` | | 100 | | 200 |
| `flags` | | 20 | | 50 |

- **A caller** is the `sub` of a token that the gateway has verified, whatever
  address or token it comes with. `security.yaml` copies it to the header
  `x-flyerbase-caller`, and the Gateway removes that header from every request
  that arrives with it. Requests without a token have their own ceiling, so they
  don't take from callers with one.
- **An address** is the client's as Envoy sees it. Behind another proxy or load
  balancer, set `clientIPDetection` in the `edge` ClientTrafficPolicy, or
  everybody shares the proxy's address. People behind one office or mobile
  network do share one.
- **IPv6.** All IPv6 addresses together count as one address, since a rule for
  each of them keeps Envoy from starting on a machine without IPv6. If your
  gateway has an IPv6 address, replace `{value: 0.0.0.0/0, invert: true}` by
  `{type: Distinct, value: "::/0"}`.
- **The browser's Firestore SDK** sends its token inside the request, where the
  gateway doesn't look, so it counts by address.
- **Several replicas.** Each Envoy replica counts for itself. With three, a client
  gets up to three times these numbers, depending on where its connections land.
  A limit across replicas needs Envoy Gateway's global rate limit, a service and
  a Redis of its own.
- **What a client gets.** 429 with `Retry-After` in seconds; a gRPC client gets
  `UNAVAILABLE`, which the Firestore SDKs try again. In the web SDK it is a
  `FlyerbaseError` with `throttled` true and `retryAfter`. Listeners and queued
  offline writes wait and try again by themselves.

To change a number for one environment, set it in its values. The names go with
the columns of the table: `caller`, `address`, `callers` and `guests`. `auth`,
`hosting`, `deploy` and `flags` have only the second and the last. `functions` is for every public Function
that doesn't say otherwise in its own `spec.http.limits`.

```yaml
edge:
  limits:
    data: {caller: 600, callers: 2000}
    hosting: {address: 100}
```

Without the chart, patch the policy in the environment's kustomization. The rules
are in the order of the table, with the one for IPv6 third:

```yaml
patches:
  - target: {kind: BackendTrafficPolicy, name: data-limits}
    patch: |-
      - op: replace
        path: /spec/rateLimit/local/rules/0/limit/requests
        value: 600
```

### Sign-in

- The `auth` route has a limit for each address, above.
- The Auth API gives one account at most 60 tokens a minute, by signing in or
  refreshing, from each of its replicas (`flyerbase-auth -account-rate`, the
  chart's `auth.accountRate`). More get 429 with `Retry-After` and the error
  `too_many_requests`.
- Passwords are checked by the identity provider. The realm in
  [`deploy/identity`](../deploy/identity) turns on Keycloak's brute force
  detection: after 10 wrong passwords an account is locked for a minute, after 20
  for two, and so on up to 15 minutes. Two wrong tries within a second also lock it
  for a minute. Failures are forgotten 12 hours after the last one. Somebody who
  knows an account's name can lock it that way, for as long as they keep trying.
  Keycloak imports a realm only once, so turn this on in the admin console of one
  that already runs (Realm settings, Security defenses).

## Local cluster

Kourier owns `localhost:8080` in the kind cluster, so reach the edge with a
port-forward; `make dev-up` prints the
command. Requests need the host header:

```sh
curl -H 'Host: demo-dev.flyerbase.localhost' \
  -H "Authorization: Bearer $TOKEN" \
  localhost:8000/v1/documents/posts/p1
```

## Checks

`hack/check-edge.sh` downloads the pinned Envoy Gateway release
(`ENVOY_GATEWAY_VERSION` in `deploy/dev/versions.env`), then:

1. validates every manifest with kubeconform against the release's CRD schemas,
   rejecting unknown fields;
2. runs `egctl x translate` on the base plus the example env. That validates
   the CRD rules, requires every route and policy to be accepted, and
   translates to xDS. It includes the routes that the Function controller makes
   for two public Functions. The offline translator ignores namespace labels, so the
   check widens the listener's namespace selector, and it does not check that
   backend Services exist;
3. does the same for what the chart renders with `edge.enabled`, with one host
   whose certificate is missing: that one waits and every other host is served.

`hack/edge-limits.sh` then starts the Envoy of that release with the translated
configuration and floods it: the client over its limit gets 429 while others on the
same route are served. It also checks what a public Function gets of a request.

`test/firebase-sdks/cluster.sh` installs an environment with `edge.enabled` on a
kind cluster, with a certificate from cert-manager, and runs the Firebase SDKs
against `https://` with the Auth API's own tokens.
