# ADR-0005: Keycloak behind a provider-neutral Auth API

| | |
|---|---|
| Status | Accepted |
| Date | 2026-12-17 |
| Deciders | Spike verdict by Claude, merged under Nick Stoddart's standing go-ahead for phase 1 tickets |
| Issue | #16 |

## Context

Open decision 5 in the [spec](../architecture/spec.md#16-decisions) asked for
Keycloak or Ory, settled by prototyping anonymous sign-in, account upgrade and a
blocking hook on both ([spec section 9](../architecture/spec.md#9-identity-and-app-attestation)).
Agents add a fourth need: on-behalf-of tokens whose authority only narrows
([agents section 5](../architecture/agents.md#5-authorization-for-agents)).

The [spike](../../spikes/identity/README.md) found that neither provider does
anonymous users, and only Kratos has a blocking hook built in. Both can be made to
upgrade a placeholder user through their admin APIs.

## Decision

Use **Keycloak** (CNCF Incubating) for credentials, federation, MFA and account
lifecycle, with one realm per project environment. Put the **Auth API** in front
of it, and have the Auth API own everything Firebase-shaped:

- anonymous users and their upgrade by linking a provider account, with the uid
  kept;
- `beforeUserCreated` and `beforeUserSignedIn` blocking hooks, failing closed;
- identity events on the log, `auth.v1.*` CloudEvents on the identity stream;
- short-lived ES256 project-scoped JWTs, published as JWKS, which are the only
  tokens the gateway accepts;
- workload, agent and on-behalf-of tokens by OAuth token exchange (RFC 8693).

The Auth API talks to Keycloak only through OIDC: it verifies Keycloak ID tokens
against the realm's JWKS. Any other OIDC provider can be listed instead.

Changed on 2026-12-29 (#1210): two optional features use more of Keycloak, and
work with no other provider. Erasure deletes users through its admin API, and
[sign-in with a password](../auth-api.md#email-and-password) uses OAuth's password
grant and the admin API. The passwords, and the lock after wrong ones, stay in Keycloak.

## Alternatives considered

- **Ory Kratos and Hydra.** Headless and API-first, with a real blocking web hook
  and a tiny footprint. Lost because open-source Kratos is single tenant (one
  deployment and database per project environment), standard OIDC tokens need
  Hydra as a second service, it is not a CNCF project, and its best feature, the
  hook, is something the Auth API has to do anyway to stay provider-neutral.
- **Zitadel.** Core moved to AGPL in 2025; ruled out for a permissive stack.
- **Auth API only, no provider.** Would mean writing password storage, MFA,
  federation and recovery flows. Not worth owning.

## Consequences

- Anonymous users cost nothing in Keycloak; they exist only in the identity log
  until upgraded.
- Hooks and events behave the same whatever provider is configured.
- Agents and workloads never touch Keycloak: they authenticate with Kubernetes
  service account tokens, which the Auth API trusts as a workload upstream.
- Keycloak is a JVM with a large footprint. The Auth API's tests use a fake OIDC
  issuer, and Keycloak should be optional in the local cluster.
- Events that happen only inside Keycloak (password change, MFA enrolment) need
  its Java event listener SPI to reach the log. Deferred until something needs them.
- Realm provisioning per project environment is a job for the project controller.

## Reopen condition

Revisit if any of these is measured:

- Keycloak needs more than 20 MiB of heap per realm, or realm creation or startup
  degrades badly, at 1,000 realms with a production database. Try Organizations in
  one realm first, then Ory.
- A first-class need appears for identity flows the Auth API would have to proxy
  in bulk (for example passkeys-first sign-up in SDKs), where Kratos's API-first
  flows would save more code than Keycloak's admin UI and federation save.
