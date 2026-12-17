# Spike: Keycloak or Ory for identity

Issue: #16. Settles open decision 5 in
[the spec](../../docs/architecture/spec.md#16-decisions). Decision recorded in
[ADR-0005](../../docs/adr/0005-keycloak-behind-auth-api.md).

## Verdict

**Keycloak, behind the Auth API, and the Auth API speaks only OIDC to it.**
Neither provider does the three things the spec asks of identity (anonymous
users that upgrade, blocking hooks, identity events on the log) without help, so
the Auth API does all three itself. Once it does, the provider is only a source
of verified OIDC ID tokens, and the deciding factors are tenancy, operations and
CNCF alignment. Keycloak wins those. Ory Kratos had the better blocking hook, but
the Auth API makes that moot.

## What was run

Both on 2026-12-17, in Docker on a 4 vCPU cloud VM:
[`keycloak.sh`](keycloak.sh) against Keycloak 26.8.3 in dev mode, and
[`kratos.sh`](kratos.sh) against Ory Kratos v26.2.0 with an in-memory database
and a blocking registration web hook ([`hook.py`](hook.py)).

## Results

| Need | Keycloak 26.8.3 | Ory Kratos v26.2.0 (+ Hydra for OIDC) |
|---|---|---|
| Anonymous sign-in | No anonymous user concept. A credential-less user can be created through the admin API (201) but cannot sign in, so it is only a placeholder. | Same: a credential-less identity can be created through the admin API, nothing more. |
| Account upgrade, same id | Works through the admin API: set a password and profile on the placeholder, then password sign-in returns an ID token whose `sub` is the placeholder's id. | Works through the admin API: add a password credential, then login returns a session for the same identity id. |
| Blocking hook | Nothing built in. Needs a Java authenticator or event listener SPI; event listeners cannot block. | Built in: a `web_hook` with `can_interrupt: true` blocked a registration (403 from the hook became a form error). With `response.parse: true` a 200 must carry a JSON body, or Kratos fails the flow with a 500. |
| Events out | Event listener SPI (Java). Built-in listeners: `email`, `jboss-logging`, `workflow-event-listener`. No webhook or CloudEvents listener in the box. | Non-blocking web hooks after each flow. |
| Tokens for the gateway | OIDC ID tokens, RS256, JWKS per realm. | Kratos sessions are opaque; `tokenize_as` turns one into a JWT with a template. Standard OIDC tokens need Hydra as well. |
| Tenancy | Realm per project environment: 50 realms in 33.9 s (0.68 s each). The server used 3.3 GiB after 52 realms in dev mode with an untuned heap, so memory per realm needs a real test. Organizations (one realm, many orgs) is the fallback. | Open-source Kratos is single tenant: one deployment and database per project environment. Multi-tenancy is a feature of Ory's hosted product. |
| Footprint | One JVM (about 3 GiB in this test). | 54 MiB for Kratos; Hydra adds another process and database. |
| Licence and governance | Apache 2.0, CNCF Incubating. | Apache 2.0, company-led, not in the CNCF. |

## What this means for the design

- **The Auth API owns anonymous users.** An anonymous user exists only in the
  Flyerbase identity log until it links a provider account. No placeholder users
  pile up in Keycloak.
- **The Auth API owns blocking hooks.** `beforeUserCreated` and
  `beforeUserSignedIn` are HTTP calls from the Auth API with a timeout, failing
  closed. They work the same with any provider.
- **The Auth API owns identity events.** It writes `auth.v1.*` CloudEvents to the
  identity stream for everything it does. Events that happen only inside Keycloak
  (password change, MFA enrolment) need its event listener SPI later; nothing in
  phase 1 needs them.
- **Swapping providers is configuration.** The Auth API trusts any OIDC issuer
  listed in its config, so Ory, Dex or a cloud IdP can stand in for Keycloak.

## Not tested

- Keycloak's memory per realm with a tuned heap and a real database, and realm
  counts in the thousands. This is the reopen condition in ADR-0005.
- Keycloak's standard token exchange. The Auth API does its own exchange into
  Flyerbase tokens, so it is not on the path.
- Ory Hydra. Kratos alone was enough to show the hook and tenancy differences.
