# Edge

Every request from outside the cluster enters through
[Envoy Gateway](https://gateway.envoyproxy.io/) on the Gateway API. The
manifests are in [`deploy/gateway`](../deploy/gateway); `make dev-up` installs
Envoy Gateway and applies them, and `hack/check-edge.sh` validates them in CI.

## Layout

- `deploy/gateway/` is cluster-wide: the `flyerbase` GatewayClass, and one
  Gateway `edge` in `flyerbase-edge` with connection limits. Only namespaces
  labelled `flyerbase.dev/edge: enabled` can attach routes to it.
- `deploy/gateway/env/` is one project env, shown for project `demo`, env
  `dev`, in namespace `fb-demo-dev` on host `demo-dev.flyerbase.localhost`.
  The Helm chart (issue #20) templates it per env.

| Route | Path | Backend | Token |
|---|---|---|---|
| `auth` | `/auth/...`, served as `/...` | `flyerbase-auth:8080` | none, it issues them |
| `data` | `/v1/documents/...`, `/v1/queues/...`, `/v1/topics/...` | `flyerbase-data:8080` | verified when present |
| `storage` | `/v1/buckets/...` | `flyerbase-storage:8080` | verified when present |
| `config` | `/ofrep/...` | `flyerbase-config:8080` | verified when present |
| `messaging` | `/v1/messaging/...` | `flyerbase-messaging:8080` | verified when present |
| `firestore` (GRPCRoute) | each `google.firestore.v1.Firestore` method | `flyerbase-firestore:8091` | verified when present |
| `firestore-web` | `/v1/projects/...`, `/google.firestore.v1.Firestore/{Listen,Write}/channel` | `flyerbase-firestore:8092` | verified when present |
| `hosting` | every path on the site hosts and `*.sites.{env host}` | `flyerbase-hosting:8080` | none, sites are public |

Functions are routed here once issue #18 lands.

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
[Auth API](auth-api.md#calling-services-with-firebase-id-tokens)).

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

### Requests per client

One client can't use up a route. Each route has these limits, in requests per
second for each Envoy replica
([`traffic.yaml`](../deploy/gateway/env/traffic.yaml)):

| Route | Each caller with a token | Each address without one | All callers together | Everyone without a token together |
|---|---|---|---|---|
| `data` | 300 | 100 | 1000 | 500 |
| `firestore`, `firestore-web` | 300 | 200 | 1000 | 1000 |
| `config` | 100 | 100 | 1000 | 500 |
| `storage` | 30 | 20 | 100 | 50 |
| `realtime` (new listeners) | 20 | 20 | 200 | 100 |
| `messaging` | 20 | 20 | 200 | 100 |
| `auth` | | 20 | | 500 |
| `hosting` | | 300 | | 1000 |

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

To change a number for one environment, patch the policy in its kustomization. The
rules are in the order of the table, with the one for IPv6 third:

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

Kourier still owns `localhost:8080` in the kind cluster. Until functions move
behind the edge, reach it with a port-forward; `make dev-up` prints the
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
   translates to xDS. The offline translator ignores namespace labels, so the
   check widens the listener's namespace selector, and it does not check that
   backend Services exist.

`hack/edge-limits.sh` then starts the Envoy of that release with the translated
configuration and floods it: the client over its limit gets 429 while others on the
same route are served.
