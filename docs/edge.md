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
| `data` | `/v1/documents/...`, `/v1/queues/...` | `flyerbase-data:8080` | verified when present |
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
- `BackendTrafficPolicy data-limits`: 1000 requests per second per Envoy
  replica on the Data API route, a 15 s request timeout, and retries only when
  the request never reached the service (connect failure or refused stream),
  so a write is never sent twice. Limits per caller need Envoy's global rate
  limit service and arrive with quotas.
- `BackendTrafficPolicy storage-limits`: 100 requests per second and a 120 s
  timeout on the Storage API route, with the same retry rule.
- `BackendTrafficPolicy firestore-limits`: 1000 requests per second on the
  Firestore routes, no request timeout (Listen and Write streams stay open),
  a 5 minute idle timeout, and the same retry rule.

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
