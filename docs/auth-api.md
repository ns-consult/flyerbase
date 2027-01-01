# Auth API

The Auth API is the only identity surface clients, functions and agents see. It
issues the tokens the gateway verifies. Why it sits in front of Keycloak is in
[ADR-0005](adr/0005-keycloak-behind-auth-api.md). Code: [`internal/auth`](../internal/auth),
binary: [`cmd/flyerbase-auth`](../cmd/flyerbase-auth).

One deployment serves one project environment, like the Data API.

## Tokens

ES256 JWTs, 15 minutes by default, signed with the newest key in the key
directory. Every key in the directory is published, so rotation is: add a key
file named by date, restart, and remove the old file once the longest refresh
token signed with it has expired.

| Claim | Meaning |
|---|---|
| `iss` | The `-issuer` flag, exactly. |
| `aud` | `fb-{project}-{env}`. The gateway must check it. |
| `sub` | User id, agent name or workload name. |
| `kind` | `user`, `agent` or `workload`. |
| `anonymous` | True for anonymous users. |
| `roles` | Roles of the subject, set by blocking hooks for users and by config for agents and workloads. |
| `minted_by` | User tokens that a server asked for: that [workload's name](#tokens-that-a-server-mints). |
| `email`, `email_verified`, `name`, `phone_number` | Users: what the [user record](#identity-events) says. `email_verified` is always there. |
| `sign_in_provider` | Users: how they [signed in](#facts-about-the-user). |
| `sign_in_sub`, `sign_in_attributes` | Users: who they are at the provider, and [what it said of them](#which-provider-somebody-came-through). |
| `claims` | Custom claims from blocking hooks, those of the user and those of this sign-in. Rules may read them. |
| `obo` | On-behalf-of tokens: the user the agent acts for. Stays the original user along a chain. |
| `obo_roles` | That user's roles, for the rules engine's second evaluation as the user. |
| `obo_email_verified` | `email_verified` of that user. |
| `agent_revision` | The agent revision acting. |
| `function_revision` | Workload tokens with `-function-revisions`: the Knative revision of the pod the service account token was issued to. The APIs stamp it on every event the workload writes as `functionrevision`. |
| `scope` | Agent tokens: the delegated scopes, space separated. |
| `sid` | Client agents: the sign-in that the token is of ([where your agents are signed in](#where-your-agents-are-signed-in)). |
| `hops` | On-behalf-of tokens: how many agents deep the chain is. |
| `act` | On-behalf-of tokens after the first hop: the previous agents, nested (RFC 8693). |

The gateway verifies the signature, `iss`, `aud` and `exp`, then forwards the
`Authorization` header unchanged, and the Data API verifies the token again
against the in-cluster JWKS (`http://flyerbase-auth.{ns}.svc.cluster.local:8080/.well-known/jwks.json`).
Envoy Gateway cannot forward a payload with list claims such as `roles` as a
header, so `X-Jwt-Payload` is stripped at the edge (see #17). A test in
`internal/auth` feeds tokens through the Data API's claim parsing so the two stay
on one contract.

Behind the edge, the auth route serves `/auth/...` as `/...`, so set `-issuer`
to the public URL of that route, for example `http://{host}/auth`; clients then
find the keys at `/auth/.well-known/jwks.json`.

Refresh tokens are JWTs too, signed with the same keys, but their audience is
`{issuer}#refresh`, so the gateway rejects them.

## Endpoints

| Method and path | Does |
|---|---|
| `GET /.well-known/openid-configuration` | Discovery: issuer, `jwks_uri`, token endpoint. |
| `GET /.well-known/jwks.json` | Public keys. Cached for 5 minutes. |
| `POST /v1/accounts:signInAnonymously` | New anonymous user. Returns a token and a refresh token. 404 `not_offered` with `"noAnonymous": true` in the [config](#config), for an app that only lets in people it knows. |
| `POST /v1/accounts:link` | Upgrade. `Authorization: Bearer <Flyerbase token>`, body `{"idToken": "<provider ID token>"}`. The uid stays the same. 409 if the provider account already belongs to another user. |
| `POST /v1/token` | OAuth token endpoint, form encoded; see below. |
| `POST /v1/accounts:mintToken` | A short-lived token of a user that a server names, like Firebase's `createCustomToken`; see [below](#tokens-that-a-server-mints). |
| `POST /v1/accounts:signInWithPassword` | Sign in with `{"email", "password"}`, where that is [switched on](#email-and-password). |
| `POST /v1/accounts:changePassword` | A new password for the caller: `{"currentPassword", "newPassword"}` with the user's own token. Answers new tokens; every other sign-in of theirs ends. |
| `POST /v1/accounts:setPassword` | A server gives a user a new password, like Firebase's `updateUser({password})`: `{"uid", "password"}`, same `Authorization` as `setClaims`. The user is signed out everywhere. |
| `POST /v1/accounts:sendSignInLink` | Send a sign-in link to an address, where that is [switched on](#email-links): `{"email", "returnUrl"}`. Answers 202, whether or not anybody has the address. |
| `POST /v1/accounts:createSignInLink` | The same link for a server that delivers it itself, like Firebase's `generateSignInWithEmailLink`. `Authorization: Bearer <token of a workload with role link-minter or admin>`. Answers `{"link", "expiresAt"}`. |
| `POST /v1/accounts:signInWithEmailLink` | Sign in with a link: `{"email", "code"}`. |
| `POST /v1/accounts:sendPasswordResetLink`, `:createPasswordResetLink` | The same two for a [new password](#a-forgotten-password). |
| `POST /v1/accounts:resetPassword` | Set a new password with such a link: `{"code", "newPassword"}`. Answers `{"email"}`. The user is signed out everywhere. |
| `POST /v1/accounts:sendPhoneCode` | Send a code to a phone, where that is [switched on](#phone-numbers): `{"phone"}`. Answers 202 `{"session", "expiresAt"}`, whether or not anybody has the number. |
| `POST /v1/accounts:signInWithPhone` | Sign in with such a code: `{"session", "code"}`. |
| `POST /v1/accounts:setClaims` | Set a user's roles and custom claims, like Firebase's `setCustomUserClaims`. `Authorization: Bearer <token of a workload with role admin>`, body `{"uid": "...", "roles": ["approver"], "claims": {...}}`. They show in the user's next token, and within seconds in services that follow the identity stream (see [Live roles](#live-roles-and-disabled-users)). 404 for an unknown uid. |
| `POST /v1/accounts:lookup` | Find people by id, by address, or by up to 100 ids, like Firebase's `getUser` and `getUserByEmail`. Same `Authorization` as `setClaims`. Body is exactly one of `{"uid": "..."}`, `{"email": "..."}` or `{"uids": ["..."]}`. Answers `{"users": [...]}` with each person's `uid`, `email`, `emailVerified`, `displayName`, `providers` (`issuer` and `sub` only), `roles`, `claims`, `disabled`, `anonymous` and `createdAt`. Addresses match without regard to case; several people with the same address are all returned, sorted by uid. Unknown, deleted and erased people are left out, so no match is an empty list. A uid is only that id, never an address or a pattern. 400 if the body is not one valid selector. 401 without a usable token, 403 for a caller that is not an admin workload, the same whether or not the person exists. A directory that cannot be read is a 5xx, never an empty list. The directory is not changed. |
| `POST /v1/accounts:create`, `:update`, `:unlink`, `:delete`, `:updateClaims`, `:list` | What a server does with [other people's accounts](#managing-users-from-a-server), like Firebase's `createUser`, `updateUser`, `deleteUser` and `listUsers`. Same `Authorization` as `setClaims`. |
| `DELETE /v1/users/me` | Erase the caller's own account and personal data ([erasure](erasure.md#self-service-deletion)). `Authorization: Bearer <the user's own token>`; workload and agent tokens, and disabled users, get 403. Needs a sign-in in the last five minutes (`auth_time`, flag `-recent-sign-in`); otherwise 401 `login_required`. Answers 202 `{"request": "<id>"}`. Only with `-self-erasure` (chart `auth.selfErasure`); 404 otherwise. |
| `GET /v1/users/me/agents` | Where the caller's own agents are signed in; see [below](#where-your-agents-are-signed-in). `Authorization: Bearer <the user's own token>`; agent and workload tokens get 403. |
| `DELETE /v1/users/me/agents/{id}`, `DELETE /v1/users/me/agents?client={name}` | End one of those sign-ins, or all of a client's. Same `Authorization`. 404 for an id that the caller doesn't have. |
| `POST /v1/revoke` | OAuth token revocation (RFC 7009), form encoded: `token` is a client agent's refresh token, and the sign-in that it is of ends. 200 also for a token that is no longer good. |
| `POST /v1/accounts:setDisabled` | Disable or enable a user, like Firebase's `updateUser({disabled})`. Same `Authorization` as `setClaims`, body `{"uid": "...", "disabled": true}`. A disabled user can't sign in or refresh, and their unexpired tokens are refused within seconds. 404 for an unknown uid. |
| `POST /v1/accounts:signOut` | Sign a user out on every device. `Authorization: Bearer <the user's own token>` (empty body, `{}` or their own `uid`), or an admin workload token with `{"uid": "..."}`. Refuses all refresh tokens from earlier sign-ins (including client agents), and access tokens already out [within seconds](#live-roles-and-disabled-users). Services that don't follow users take those until they expire, at most 15 minutes later. Answers `{"uid", "validSince"}`. 404 for an unknown uid. |
| `POST /v1/introspect` | Whether an access token is [still good](#checking-a-token-in-your-own-server) (RFC 7662), form encoded: `token`. `Authorization: Bearer <token of any workload>`; users and agents get 403. |

One account gets at most 60 tokens a minute by signing in or refreshing, from each
replica (`-account-rate`, the chart's `auth.accountRate`). More get 429
`too_many_requests` with `Retry-After` in seconds. [Edge](edge.md#sign-in) has the
other limits on signing in.

### Live roles and disabled users

A token lives 15 minutes, so on its own a removed role, a disabled user or
one who was signed out everywhere would keep working until it expires. The Data API (with task enqueue), the
realtime gateway, storage, messaging, config and the model gateway therefore
follow the identity stream (`internal/liveauth`,
flag `-live-roles`, on by default). Each user's latest event in
`FB_{P}_{E}_AUTH` holds their current `roles`, `disabled` flag and `validSince`; the
service keeps those in memory and, on every request:

- uses the stream's roles in place of the token's `roles`, and for an agent
  acting for a user, in place of `obo_roles`. Agents' and workloads' own roles
  come from config and stay as issued;
- answers 401 for a disabled or deleted user, or an agent acting for one. The
  token still authenticates; the user is refused;
- answers 401 for a token of a sign-in from before `accounts:signOut`, and for
  an agent's token that goes back to such a sign-in. `auth_time` in the token
  says when that was; an agent's token has it of the user it acts for. A token
  from a sign-in after it works at once. The time is compared to the
  nanosecond (`auth_time_ns`); a Firebase ID token only has the second, so one
  from a sign-in in the same second as the sign-out is refused too.

The realtime gateway also re-authorizes a user's open listeners when their
roles change, as on a token refresh, so documents they may no longer see are
removed. The SSE listeners of a user who was disabled or signed out everywhere end with an `error` event (status
401), and their WebSockets close with code 4003.

The change shows up as soon as the event reaches the service, normally well
under a second. Users the stream has no record of, and every user before a
service has read the stream once at start (it waits up to 10 seconds), keep
their token's claims. Memory is one small entry per user in the environment.

Services that don't follow the stream, such as the tool gateway, the shared
problems desk and your own, take a token until it expires, at most 15 minutes
after it was issued, unless they ask whether it is still good.

### Facts about the user

Rules and servers written for Firebase read facts from the ID token. A Flyerbase token
has them too, in other places:

| Firebase ID token | Flyerbase token | Imported Firestore rules |
|---|---|---|
| `email`, `email_verified`, `name`, `phone_number` | the same | `request.auth.token.email` and so on |
| `firebase.sign_in_provider` | `sign_in_provider` | `request.auth.token.firebase.sign_in_provider` |
| `auth_time`, `sub` | the same | the same, and `user_id`, which is `sub` |
| A custom claim, at the top: `plan` | in `claims`: `claims.plan` | `request.auth.token.plan` |

So an imported rule decides the same for both tokens. In your own Cedar policies,
`principal.token` has the names of the third column and `principal.emailVerified` is
`email_verified`. A server that reads custom claims from the token itself has to look in
`claims`. A custom claim named like one of the facts doesn't hide the fact.

`sign_in_provider` is `anonymous`, `password` (also for an email link, as in Firebase),
`phone`, `custom` for a [token that a server mints](#tokens-that-a-server-mints),
`google.com` or `apple.com` for Google or Apple as an upstream, and what a Firebase token
said when it was exchanged. Any other upstream is called by its issuer's URL, unless its
`signInProvider` in the [config](#config) gives it a name such as `oidc.acme`. For the
provider behind a Keycloak realm, see [below](#which-provider-somebody-came-through). The value stays the same when
the token is refreshed. It is missing for somebody who signed in before tokens had it,
until they sign in again.

`emailVerified` is false when the provider didn't say that the address is verified. Before
these facts were in the token it was true for everybody who isn't anonymous.

A new address or name at the provider is in the tokens from the next sign-in on
([where they come from](#identity-events)).

A token stays small: a name over 256 bytes or an address over 320 is left out. Everything
else, such as the other providers of the account, is only in the user record
(`accounts:lookup`).

### Which provider somebody came through

If your customers sign in through their own SAML or OIDC provider, a hook, a rule or a
server can tell which one it was, who the person is there, and what the provider said of
them. A client can't change any of it.

| Firebase ID token | Flyerbase token | Hooks |
|---|---|---|
| `firebase.sign_in_provider` | `sign_in_provider` | `signIn.provider` |
| `firebase.identities["saml.acme"]` | `sign_in_sub` | `signIn.sub` |
| `firebase.sign_in_attributes` | `sign_in_attributes` | `signIn.attributes` |

Imported Firestore rules read them in the first column's places, under
`request.auth.token`. They are of the last sign-in, and refreshed tokens keep them. The
user record doesn't have them, since one user can have several providers.

The Auth API sees one issuer for all providers behind a realm. `federation` in the
[config](#config) says where its tokens name the provider, and which attributes go on:

```json
{"issuer": "https://keycloak.example/realms/acme-dev", "audience": "flyerbase-app", "kind": "user",
 "federation": {
   "providerClaim": "identity_provider", "subjectClaim": "identity_provider_identity",
   "providers": {
     "saml.acme": {"attributes": {"department": "acme_department"}},
     "bee": {"name": "oidc.bee"}
   }}}
```

- `providers` are by their alias in the realm. `name` is what Flyerbase calls one, by
  default the alias. A provider that isn't listed is passed on under its alias, without
  attributes.
- `attributes` has a name and the claim to take it from. The Auth API passes on nothing
  else of the token and logs no values. The [identity events](#identity-events) say which provider each
  sign-in came through, not its attributes. Keycloak keeps those that you import into a user there.
- Without the claim, somebody signed in at the realm itself, and `sign_in_provider` is the
  issuer. A check that asks for `saml.acme` refuses them.
- Attributes over 2 KiB as JSON are left out of the token, which then has
  `"sign_in_attributes_left_out": true`. Hooks get them all.
- A Firebase project as an upstream takes only `providers`, with the names in
  `firebase.sign_in_attributes` as claims:
  `{"providers": {"saml.acme": {"attributes": {"department": "department"}}}}`.

In the realm:

1. On the app's client, add two mappers of the type "User Session Note", for the notes
   `identity_provider` and `identity_provider_identity`, each to a claim of that name in
   the ID token.
2. The second note is the person's username at the provider: for SAML the NameID. For an
   OIDC provider, add a "Username Template Importer" with the template `${CLAIM.sub}` and
   the target `BROKER_USERNAME`, and it is their `sub`.
3. For each attribute, add an "Attribute Importer" to the provider, with the sync mode
   "force", so that each sign-in brings the value of the day. Import into a user attribute
   that only this provider writes, such as `acme_department`. A "User Attribute" mapper on
   the client puts it into the ID token.
4. In the realm's user profile, let only administrators edit these attributes (for
   unmanaged ones: "Only administrators can write"). Otherwise people can change their own.

`TestKeycloakBrokeredProviders` in `internal/auth` sets a realm up like this and signs in through
a SAML and an OIDC provider.

### A realm as code

`flyerbase realm apply` makes a Keycloak realm have what a file says, so its settings can
live in Git and go through review. Keycloak's own import skips a realm that is there
already; this changes it. Nothing restarts, and nobody is signed out.

```sh
export GOOGLE_CLIENT_ID=... GOOGLE_CLIENT_SECRET=...
flyerbase realm apply realm.json -keycloak https://keycloak.example \
  -admin admin -admin-password-file password -dry-run
# would be updated client flyerbase-web: redirectUris
# client old-app is not in the file, and stays
# would be updated realm: failureFactor
```

- **The file** has the form that Keycloak imports and exports, like
  [`demo-dev-realm.json`](../deploy/identity/demo-dev-realm.json). It can have the realm's
  settings, `clients` with their mappers and scopes, `clientScopes`, `clientScopeMappings`,
  `roles.realm`, `identityProviders` and their mappers, the user profile, and the roles of
  clients' service accounts in `users`. Anything else, such as people, groups and sign-in
  flows, is an error, and so is a setting that Keycloak doesn't take.
- **`${NAME}`** stands for the environment variable `NAME`, so that no secret is in the file.
  One that isn't set is an error.
- **What the file doesn't name stays**, by the field: a client's name that you set by hand
  isn't touched if the file has none. Lists are the exception. `redirectUris`,
  `defaultClientScopes`, a service account's roles and the user profile become what the file says.
- **Nothing is deleted.** To switch a client or a provider off, set `"enabled": false`. A
  realm is on unless the file says otherwise.
- **Running it again** changes nothing. The secret of a sign-in provider is written each time,
  since the realm doesn't show the one it has.
- **It stops at the first error**, and what it did until then stays. Run it again after mending
  the file. A new realm is off until all of it is there.
- **Who may**: an administrator of the whole Keycloak, or a client of the realm
  (`-realm-client`, `-realm-secret-file`) whose service account has the `realm-management`
  role `realm-admin`, with the client scope `kc-admin-api`. The client can't make a new
  realm. Whoever has its secret can sign in as anybody.

The customers' providers of the next section stay out of the file, and it doesn't list them.

### A provider for each customer

`flyerbase providers` keeps the SAML and OIDC providers of a Keycloak realm as a file
says, so a script can add a customer without the admin console. Nothing restarts.

```sh
flyerbase providers apply providers.json -realm https://keycloak.example/realms/acme-dev \
  -realm-client providers -realm-secret-file secret
# created saml.acme
# updated oidc.bee: displayName
```

```json
[{"providerId": "saml.acme", "displayName": "Acme",
  "idpEntityId": "https://idp.acme.example", "ssoURL": "https://idp.acme.example/sso",
  "x509Certificates": ["-----BEGIN CERTIFICATE-----\n..."],
  "profile": {"email": "mail", "firstName": "givenName", "lastName": "sn"},
  "attributes": {"department": "acme_department"}},
 {"providerId": "oidc.bee", "issuer": "https://login.bee.example",
  "clientId": "flyerbase", "clientSecretFile": "bee-secret"}]
```

- The fields are those of Firebase's Admin SDK, so what `listProviderConfigs` returns for
  `saml` and `oidc` can go into the file. Add a client secret to each OIDC provider: the
  realm uses the code flow. `callbackURL` and `responseType` are read and not used.
- **Running it again** changes nothing. A provider that isn't in the file stays, unless you
  give `-prune`. `-dry-run` says what would change. Settings and mappers that you made by
  hand in the realm stay too. An OIDC client secret is written each time, since the realm
  doesn't show the one it has.
- **The client** `-realm-client` needs a service account with the `realm-management` role
  `manage-identity-providers`, and the client scope `kc-admin-api`. Use one of its own. Whoever has its secret can sign in as
  anybody, by adding a provider.
- **`profile`** has the provider's names of the person's address and names. A SAML
  provider usually needs it. What is missing, the realm asks the person for at their first sign-in.
- **`attributes`** are written to the user in the realm, by the name on the right. To pass
  them on in tokens, add the claim to the realm's client and to `federation`, as
  [above](#which-provider-somebody-came-through). The Auth API
  reads its config when it starts, so this part does need a restart.
- **`trustEmail`** is off: an address that a customer's provider names isn't verified. With
  it on, that provider can vouch for any address, those of your other customers too.
- **`"enabled": false`** switches a provider off. `flyerbase providers delete ID` also
  deletes the realm's links of everybody who signed in through it.

**What the customer's administrator enters.** `flyerbase providers list` prints it for each
provider, and it stays the same:

| | Value |
|---|---|
| Assertion consumer (ACS) URL, or redirect URI for OIDC | `https://keycloak.example/realms/acme-dev/broker/saml.acme/endpoint` |
| Service provider's entity ID | the realm's issuer, `https://keycloak.example/realms/acme-dev`, or `rpEntityId` |

Firebase's ACS URL is `https://PROJECT.firebaseapp.com/__/auth/handler`, so each customer
has to change theirs, or add the new one next to it. With `rpEntityId` as in Firebase, the entity ID stays.
The person's name at the provider, the NameID, must stay the same too.

**A new signing certificate.** Put both into `x509Certificates` and apply. The realm takes
answers signed with either. Once the customer has changed over, take the old one out and
apply again. `list` prints when each ends.

**Signing in.** The app names the provider in `kc_idp_hint`, and the realm goes straight there:

```text
https://keycloak.example/realms/acme-dev/protocol/openid-connect/auth
  ?client_id=flyerbase-app&redirect_uri=https://app.example/signed-in
  &response_type=code&scope=openid%20email%20profile
  &state=...&code_challenge=...&code_challenge_method=S256
  &kc_idp_hint=saml.acme
```

It exchanges the code for an ID token at the realm, and that one for a Flyerbase token at
[`POST /v1/token`](#endpoints). The realm's own sign-in page lists none of these providers, and
a wrong name shows that page. How the app knows which one to name is up to it: by the
customer's own host name, say. The name isn't a secret, so don't rely on it.

`TestKeycloakProviders` in `internal/auth` does all of this with a real Keycloak and 62 providers.
It wasn't tried with a company's own provider.

### Tokens that a server mints

A server that you trust can get a token of any user, to call the APIs as that user or to
hand to a job: `POST /v1/accounts:mintToken` with the token of a workload that has the
role `token-minter` (or `admin`, which includes it). A workload without the role, a user
and an agent get 403.

```json
{"uid": "u1", "claims": {"reason": "export", "runId": "r1"}, "expiresIn": 300}
```

The answer is that of any sign-in, without a refresh token.

- **Lifetime.** `expiresIn` is in seconds. At most, and if you leave it out, it is 15
  minutes, like every access token (`-ttl`). Ask for another token when it ends.
- **Claims.** `claims` are in this token only, over the user's own custom claims of the
  same name. They don't change what is stored, and the user's next token doesn't have
  them. They may be 1,000 bytes of JSON. These names are refused, as on Firebase: `acr`,
  `amr`, `at_hash`, `aud`, `auth_time`, `azp`, `cnf`, `c_hash`, `exp`, `firebase`, `iat`,
  `iss`, `jti`, `nbf`, `nonce` and `sub`.
- **What rules see.** The caller is the user, with their roles. The claims are in
  `principal.token`, along with the mark `principal.token.firebase.sign_in_provider ==
  "custom"`, so an imported Firestore rule that checks
  `request.auth.token.firebase.sign_in_provider == 'custom'` works as it is. The mark for your own servers is the claim
  `minted_by`, the name of the workload, which [introspection](#checking-a-token-in-your-own-server)
  gives too.
- **What events say.** An event that the token causes has the user as its author
  (`authtype` `user`, `authid` the uid), as if they had signed in. The Auth API logs each
  minted token, with the workload's name.
- **Users.** A uid without a user record gets 404. With `"create": true`, the record is
  made, as Firebase does when somebody first signs in with a custom token; blocking hooks
  don't run. A disabled user gets 403, and a deleted user's uid 404, also with `create`.
  Disabling, deleting or signing out the user ends the tokens already out
  [within seconds](#live-roles-and-disabled-users).
- **What it can't do.** It isn't a sign-in: with it, nobody can link an account, sign out,
  delete the account, connect an agent or hand the token to one to act for the user
  (403). An agent that [events start](#event-delegation) still acts for the user whose
  event it was, with its own grant and without the token's claims.

**An agent of the user's.** With `client`, the token is of the user's [own agent](#client-agents) of
that name, and not of the user: `sub` is `client:{client}:{uid}`, `obo` the user, and the scope
the client's grant. `model` says what it runs on, if you know it. A person can have several of one
kind: `claude-code-2` has the grant of `claude-code` if the config has no client of its own by that name.
This is for a server that people give their agents' keys to; it decides at each call whether an agent
gets another token, and there is no sign-in on the person's list of devices. `claims` can't go with it.

```json
{"uid": "u1", "client": "claude-code-2", "model": "claude-opus-5-6", "expiresIn": 300}
```

### Managing users from a server

A workload with the role `admin` does what an app's server does with the Firebase Admin
SDK. Every call is a POST with a JSON body, and an unknown field is a 400.

```sh
curl https://auth.example.com/v1/accounts:create -H "Authorization: Bearer $ADMIN" \
  -d '{"email": "ann@example.com", "emailVerified": true, "displayName": "Ann Lee", "claims": {"team": "red"}}'
# {"uid":"01J...","email":"ann@example.com", ...}
```

| Call | Body | Does |
|---|---|---|
| `accounts:create` | `uid`, `email`, `emailVerified`, `displayName`, `password`, `roles`, `claims`, `disabled`, all optional | Makes a user before they ever sign in. Without `uid` the server makes one. |
| `accounts:update` | `uid`, and any of `email`, `emailVerified`, `displayName`, `password` | Changes those and leaves the rest. All of one call is one identity event. `""` removes the name. |
| `accounts:unlink` | `uid`, `provider`: `{"issuer", "sub"}` as `accounts:lookup` shows it | Takes a provider account off the user. It signs nobody in any more. The one of the realm that keeps passwords takes the password with it. |
| `accounts:delete` | `uid` | Ends the account; see below. |
| `accounts:updateClaims` | `uid`, `set`: an object, `remove`: a list of names, `if`: an object | Sets and removes single claims. Answers all claims. |
| `accounts:list` | `pageSize` (100, at most 1000), `pageToken` | Users in the order in which they were created, and `nextPageToken` if there are more. |

`create`, `update` and `unlink` answer the user with the fields of `accounts:lookup`, and
each of `list`'s `users` has them too.

| Error | |
|---|---|
| 404 `not_found`, `not_linked` | There is no such user, or they don't have this provider account. |
| 404 `not_offered` | A password, where [passwords](#email-and-password) are off. |
| 409 `uid_already_in_use` | Somebody has the uid, or had it: a deleted user's uid isn't given out again. |
| 409 `email_already_in_use` | A user has the address, whatever the case of its letters, or the realm that keeps passwords has it. |
| 409 `stale_claims` | A claim isn't what `if` says. |
| 400 `weak_password` | The realm's rules refuse the password. |
| 502 `password_pending` | The user is there, but the realm failed at the last step. Give the password again with `accounts:update`. |

**How the user signs in.** With the password, with an [email link](#email-links), or through
any provider that vouches for the address (`email_verified`). At the first such sign-in the
provider account is linked, and the uid is the one from `accounts:create`. The same goes for
somebody whose address `accounts:update` set, and for somebody who signed up with an email
link. Users from an import or from a provider aren't found by their address, and an upstream
with [`preserveSubject`](#keeping-upstream-uids) always gives its own uid. So list only
providers as upstreams whose `email_verified` you trust.

If you don't say `emailVerified`, the address is only claimed. Whoever then proves that it is
theirs, with a link or through a provider, gets the account, and the password and the
provider accounts from before end, as in Firebase. A new address is unverified too unless the
call says otherwise. [Blocking hooks](#blocking-hooks) don't run for `accounts:create`;
`beforeUserSignedIn` runs at the sign-in.

**Claims.** `accounts:setClaims` replaces the roles and all claims. `accounts:updateClaims`
leaves alone what it doesn't name. To write something that depends on what you read, say what
that was, with `null` for a claim that wasn't there:

```json
{"uid": "u1", "set": {"teams": ["red", "blue"]}, "remove": ["trial"], "if": {"teams": ["red"]}}
```

If somebody changed `teams` meanwhile, nothing is written: read it again. All claims together
have at most 64 KiB. They are in every token, so keep them far smaller.

**Deleting.** `accounts:delete` ends the account at once: nobody signs in to it, tokens that
are out are refused [within seconds](#live-roles-and-disabled-users), and its account in the
realm that keeps passwords is deleted. The address and the provider accounts are free, so
that a sign-up that failed later on can be taken back and tried again. It is not
[erasure](erasure.md): the user's documents and files stay, and so do the earlier events in the
identity stream, with their address and name. To remove those, ask for erasure, before or
after. If a call fails halfway, the same call again finishes it.

**Both stores.** The user is in the identity stream, and a password in the realm. A create
that fails leaves nothing in either. Until the user's record is written, the account in the
realm is switched off. If the Auth API itself dies halfway, the address can be had again
after five minutes. The realm has to let the client change a username
(*Edit username*), since a user who came [with an import](#into-a-keycloak-realm) is called
as their address there.

**Pages.** A user who is there all the while is on one page exactly, also if they change
meanwhile.

### Email and password

Off by default. With `passwords` in the [config](#config), an app keeps its own
form for an address and a password, as with Firebase's
`signInWithEmailAndPassword`:

```sh
curl https://auth.example.com/v1/accounts:signInWithPassword -d '{"email": "ann@example.com", "password": "..."}'
```

The answer is that of any sign-in, and [blocking hooks](#blocking-hooks) run. The
passwords are in a Keycloak realm, which hashes them with its own algorithm. The
Auth API passes them on and never stores or logs one.

```json
{
  "upstreams": [
    {"issuer": "https://id.example.com/realms/acme", "audience": "flyerbase-auth", "kind": "user"}
  ],
  "passwords": {
    "issuer": "https://id.example.com/realms/acme",
    "clientId": "flyerbase-auth",
    "clientSecretFile": "/secrets/keycloak-client-secret",
    "attemptsPerMinute": 10,
    "firebaseHash": {
      "signerKeyFile": "/secrets/firebase-signer-key",
      "saltSeparator": "Bw==", "rounds": 8, "memCost": 14
    }
  }
}
```

**The realm** needs these settings. [The one that the tests
load](../internal/auth/testdata/password-realm.json) into a real Keycloak has them all:

- A confidential client with *Direct access grants* and a service account. The
  service account has the `realm-management` role `manage-users`, and the client has
  the client scope `kc-admin-api`, without which Keycloak refuses it since version
  26.8.2. List the client as an upstream, as above.
- *Brute force detection*, which is off in a new realm.
- `firstName` and `lastName` not required in the user profile. Otherwise Keycloak
  lets nobody in who has no name, which is most people from Firebase.
- *Edit username*, if a server changes the address of somebody who came with an import.
- Unmanaged attributes *Only administrators can view and edit* them, if you carry
  Firebase's hashes over.
- A password policy that takes the passwords people have. Firebase's own minimum is
  6 characters. Whoever's password the policy refuses gets 400 `weak_password` and
  needs a new one.

**Passwords from Firebase** go on working. The import puts the hashes into the realm
([how](#into-a-keycloak-realm)), as an attribute that only administrators can read.
At somebody's first sign-in the Auth API checks the password against it, gives the
password to the realm, and removes the attribute. A hash counts only as long as the
user has no password in the realm, so a new password always wins. `firebaseHash` has
the four parameters of your project: in the Firebase console under Authentication,
Users, *Password hash parameters*. The signer key is a secret.

**Wrong passwords.** A wrong password, an address that nobody has, a user without a
password and one who is blocked or locked all get the same 401 `invalid_grant`, after
half a second at least. Two things slow guessing down:

- An address has 10 tries a minute (`attemptsPerMinute`) from each replica, whether
  somebody has it or not. More get 429 with `Retry-After`.
- Keycloak counts the wrong ones and locks the account for a while, longer each time.
  The right password is refused meanwhile. How many and how long are the realm's
  settings. It counts for Firebase's hashes too.

[Edge](edge.md#sign-in) has the limits for each caller. The Auth API calls Keycloak, so
Keycloak's own log names the Auth API as the caller of these sign-ins.

**New passwords** have at least 6 characters, or as many as the realm asks for; others
get 400 `weak_password`. Changing one asks for the current one. Tokens and refresh tokens
from before stop working, as in Firebase.

**Not here yet:** signing up with a password. A server can [create the
user](#managing-users-from-a-server), or people sign up with an [email
link](#email-links). Somebody with a second factor signs in on Keycloak's page.

#### A forgotten password

With [`emailLinks`](#email-links) on too, people get a link by email with which they set a
new password, as with Firebase's `sendPasswordResetEmail`. `accounts:sendPasswordResetLink`
takes the same `{"email", "returnUrl"}` as the one for signing in, and counts for the same
limits. The link has `mode=resetPassword`. The page there asks for the new password:

```sh
curl https://auth.example.com/v1/accounts:resetPassword -d '{"code": "...", "newPassword": "..."}'
```

The answer has the address, and the person then signs in with it. Every sign-in from
before ends, and the address is verified from then on. A password that the rules refuse (400
`weak_password`) doesn't use the link up. The other errors are those of
[email links](#email-links). Whoever has no account in the realm, such as somebody who only
ever used Google, gets no mail. `resetSubject` and `resetText` beside `subject` and `text`
are what the mail says; a hook gets `"kind": "resetPassword"`.

Prefer this to *Forgot password* on Keycloak's own page, which doesn't end the sign-ins that
are there.

### Email links

Off by default. With `emailLinks` in the [config](#config), people sign in with a
link that they get by email, as with Firebase's `sendSignInLinkToEmail`:

```sh
curl https://auth.example.com/v1/accounts:sendSignInLink \
  -d '{"email": "ann@example.com", "returnUrl": "https://app.example.com/finish"}'
```

The mail's link is the return URL with `mode=signIn` and a code in `oobCode`, the names
that Firebase uses. The page there sends the code and the address, and gets tokens as
from any sign-in:

```sh
curl https://auth.example.com/v1/accounts:signInWithEmailLink -d '{"email": "ann@example.com", "code": "..."}'
```

Keep the address on the device when you ask for the link, and ask the person for it if they
open the link on another one. Don't put it into the link: it is what keeps somebody from
passing off a link to their own account as yours. Mail scanners open links too. They do no
harm as long as the page sends the code from a script or a button, and not by a redirect.

| Error | |
|---|---|
| 400 `link_expired` | It was good for `lifetimeMinutes`, an hour by default. |
| 400 `link_used` | A link works once. |
| 400 `link_invalid` | A wrong code, or the link is for another address. A link is also forgotten a day after its end. |
| 403 `access_denied` | The user is disabled, a hook refused, several accounts have the address, or nobody has it and `signUp` is off. |

```json
{
  "emailLinks": {
    "returnUrls": ["https://app.example.com/finish"],
    "lifetimeMinutes": 60,
    "signUp": false,
    "perAddressAnHour": 5,
    "perCallerAnHour": 30,
    "mail": {
      "smtp": {
        "addr": "smtp.example.com:587", "tls": "starttls",
        "username": "acme", "passwordFile": "/secrets/smtp-password",
        "from": "Acme <noreply@example.com>"
      },
      "subject": "Sign in to Acme",
      "text": "Open this link within {minutes} minutes:\n\n{link}\n"
    }
  }
}
```

**Whose account it is.** The link signs in the user who has the address and keeps their
uid. The address is verified from then on. With `signUp` somebody new gets an account;
without it they get no mail. [Blocking hooks](#blocking-hooks) run as for any sign-in, with
`"issuer": "email"` as the provider.

If the address wasn't verified before, somebody else may have made that account with it, to
be in it once its owner comes. So all other ways in end, as in Firebase: earlier sign-ins, the password,
and accounts of identity providers. Such a provider account gets 403 `credential_unlinked` until the user
links it again with `accounts:link`. Of several users with one address, the one whose address
is verified gets in.

**Return URLs** are pages of your app. An entry allows its page and everything below it, on
that host and port only. They need https, except on `localhost`.

**Limits.** An address gets 5 mails an hour (`perAddressAnHour`), whoever asks, and a network
address can ask for 30 (`perCallerAnHour`). More get 429 with `Retry-After`. Each replica
counts for itself. The caller's address is the last one in `X-Forwarded-For`, which the
[edge](edge.md) sets; private addresses don't count, since they are proxies. What a server
makes with `createSignInLink` isn't limited.

**Sending the mail.** One of these two; with neither, only servers get links:

- `smtp`: a mail server of yours. `tls` is `starttls` (the default), `tls` for port 465, or
  `none` for a relay inside the cluster that needs no sign-in. `subject` and `text` are the mail, in plain
  text.
- `hook`: a URL of yours that sends the mail itself, for a layout or a provider of your own. It
  gets `{"kind": "signIn", "email", "link", "expiresAt"}` as a POST and answers 2xx once it
  has the mail. The link lets in whoever has it, so send it to that address only, don't log it, and
  let only the Auth API reach the hook.

A mail that isn't taken is tried three times within a few seconds. After that the log says
so, and the person has to ask again.

The Auth API keeps each link's hash, not the link, in the stream `FB_{P}_{E}_AUTHLINKS`,
with the address until the link is used, and for a day after its end at most. It also keeps
everybody's address in memory, to find them without reading the whole stream.

### Phone numbers

Off by default. With `phones` in the [config](#config), people sign in with a code that
they get by text message, as with Firebase's `signInWithPhoneNumber`:

```sh
curl https://auth.example.com/v1/accounts:sendPhoneCode -d '{"phone": "+49 151 12345678"}'
# {"session":"...","expiresAt":"..."}
curl https://auth.example.com/v1/accounts:signInWithPhone -d '{"session": "...", "code": "123456"}'
```

The second answers tokens as any sign-in does. Keep the session in the app and out of the
message: a code is good only together with it.

| Error | |
|---|---|
| 400 `code_invalid` | A wrong code. After five of them, or once the code was used, the session is over and the person asks for a new one. |
| 400 `code_expired` | It was good for `lifetimeMinutes`, 5 by default. |
| 400 `invalid_request` | Not a number with its country's code, or its country isn't in `countries`. |
| 403 `access_denied` | A hook refused, or the user was disabled since the code was sent. |
| 429 `too_many_requests` | One of the limits below, with `Retry-After`. |

```json
{
  "phones": {
    "countries": ["+49", "+1"],
    "hook": "http://send-text.acme-prod.svc.cluster.local",
    "text": "{code} is your code for Acme. It is good for {minutes} minutes.",
    "lifetimeMinutes": 5,
    "signUp": false,
    "perNumberAnHour": 5,
    "perCallerAnHour": 20,
    "perDay": 1000
  }
}
```

**Sending the message** is up to `hook`, a URL of yours that passes it to a provider of text
messages. It gets `{"phone", "code", "text", "expiresAt"}` as a POST and answers 2xx once it has the
message. The code lets in whoever has it, so don't log it, and let only the Auth API reach the
hook. A message that isn't taken isn't tried again, since it may have been sent and charged;
the person asks for another. On your own computer, `"log": true` in place of `hook` writes
the codes to the log.

**What it can cost.** Fraudsters have messages sent to numbers that they earn from. Four things
bound that:

- `countries` must name the beginnings of the numbers that you serve. Others get nothing.
  `+1` is also the Caribbean; name area codes, such as `+1212`, to leave parts out.
- `perDay` is the most messages of a day (UTC), of all replicas together. It bounds the bill,
  and once it is reached nobody can sign in by phone until midnight. Set it well above a busy day.
- `perNumberAnHour` and `perCallerAnHour` count for one number and one network address, as for
  [email links](#email-links), each replica for itself.
- Without `signUp`, only numbers that somebody has get a message.

**Whose account it is.** The user with the provider `{"issuer": "phone", "subject": "+4915112345678"}`,
which an [import from Firebase](#importing-users) brings along. With `signUp` a number that nobody has gets
a new user. [Blocking hooks](#blocking-hooks) run as for any sign-in, with `"issuer": "phone"`. A number that
was unlinked from its user gets no message until a user has it again.

**Not here yet:** adding a number to an account that exists, a number as a second factor, and the claim
`phone_number` in tokens, which some imported rules read.

The stream `FB_{P}_{E}_AUTHCODES` keeps the number and a hash of the code until ten minutes after
the code's end. The number goes earlier if the code is used.

### Checking a token in your own server

A server that verifies tokens itself with the JWKS sees that a token is genuine
and hasn't expired. To know that its user wasn't disabled, deleted or signed
out since, which Firebase's `verifyIdToken(token, true)` does, it asks:

```sh
curl https://auth.example.com/v1/introspect \
  -H "Authorization: Bearer $WORKLOAD_TOKEN" -d token="$TOKEN"
# {"active":true,"iss":"https://auth.example.com","sub":"u1","kind":"user","iat":1798000000,"exp":1798000900,"auth_time":1797990000}
```

`{"active":false}`, with nothing else, is a token that isn't good: it doesn't
verify, has expired, or its user, or the one that an agent acts for, is
disabled, gone or was signed out everywhere since that sign-in. The same goes
for a client agent whose sign-in was removed. The answer is from the directory
itself, so there is no delay. Any workload may ask; it needs no role. The Auth
API only knows its own tokens, so a Firebase ID token is never active here.

It is a request for each check. Ask where it matters, such as before a payment,
and verify by the JWKS elsewhere. In Node.js the bridge kit has a
[`verifyIdToken`](../migrate/firebase-bridge/README.md#check-who-calls-an-onrequest-function) for that.

`POST /v1/token` takes:

| `grant_type` | Other fields | Returns |
|---|---|---|
| `refresh_token` | `refresh_token` | A new ID token. Deleted or disabled users fail here. |
| `urn:ietf:params:oauth:grant-type:token-exchange` | `subject_token` = provider ID token, `subject_token_type` = `urn:ietf:params:oauth:token-type:id_token` | Sign-in. Creates the user on first sign-in. |
| token exchange | `subject_token` = Kubernetes service account token, `subject_token_type` = `urn:ietf:params:oauth:token-type:jwt` | The workload's token, or the agent's own token (its full grant, acting for no one). |
| token exchange | `subject_token` = user token or on-behalf-of token, `actor_token` = the agent's service account token, optional `scope` | An on-behalf-of token for the agent. |
| token exchange | `subject_token` = the person's user token, `subject_token_type` = `urn:ietf:params:oauth:token-type:jwt`, `requested_token_type` = `urn:flyerbase:params:oauth:token-type:client-agent`, `client_id`, optional `model` and `scope` | A token for the person's own agent, and a refresh token it keeps. See [Client agents](#client-agents). |
| token exchange | `subject_token` = a CI job's identity token, `subject_token_type` = `urn:ietf:params:oauth:token-type:jwt`, `requested_token_type` = `urn:flyerbase:params:oauth:token-type:deploy` | A deploy token. See [A credential that can only deploy](#a-credential-that-can-only-deploy). |
| token exchange | `subject_token` = `{sequence}:{event id}`, `subject_token_type` = `urn:flyerbase:params:oauth:token-type:event`, `actor_token` = the agent's service account token | An on-behalf-of token for whoever caused that event. See [Event delegation](#event-delegation). |

Every response has the RFC 6749 shape: `access_token`, `token_type`, `expires_in`,
`issued_token_type`, and where relevant `refresh_token`, `scope` and `uid`.
Errors have `error` and `error_description`: 400 `invalid_request`,
401 `invalid_grant`, 403 `access_denied`, 409 `credential_already_in_use`.

## Delegation: authority only narrows

For an on-behalf-of token, the Auth API computes the scope as the requested
scope, intersected with the subject token's scope (none for a user token, meaning
unrestricted), intersected with the agent's own grant. Asking for anything
outside that is a 403, not a silent trim, so a misconfigured agent fails loudly.
The token never outlives the subject token, `hops` grows by one per agent up to
`maxHops` (default 4), and `obo` stays the original user. An agent's own token
(no `obo`) cannot be delegated from.

This covers the token half of
[agents section 5](architecture/agents.md#5-authorization-for-agents). The
rules engine half, evaluating the agent and then the user, is in
[rules](rules.md#agents).

## Event delegation

An agent woken by an event has no user token to exchange. Instead it names
the event that woke it, by stream sequence and id, and the Auth API looks it
up in the streams listed in `eventStreams`. The authority it hands out is
that of whoever caused the event as the log recorded it: the event's author,
or the user an agent author was acting for. What the event's content says
plays no part, which is what keeps a prompt-injected flyer from borrowing
anyone's authority.

- The event must exist at that sequence with that id, be of a type listed in
  the agent's `triggers`, and be younger than `maxEventAge` (default a week,
  so prompt replays still work).
- System and workload events delegate nothing.
- `obo_roles` are the user's current roles from the directory.
- `scope` is the agent's grant, `hops` is the event's hops plus one, capped
  by `maxHops`. The token lives five minutes.

The agent runtime does this exchange for agents with
`delegation.mode: onBehalfOf`; see [agents](agents.md).

## A credential that can only deploy

A CI service gives each of its jobs a signed token that says which repository, branch or
environment the job belongs to. The Auth API can exchange that for a token that deploys what
you name, and does nothing else. Nothing secret is stored in CI. In the [config](#config):

```json
{
  "upstreams": [
    {"issuer": "https://token.actions.githubusercontent.com", "audience": "fb-acme-prod", "kind": "deployer"}
  ],
  "deployers": [
    {"name": "www-production", "issuer": "https://token.actions.githubusercontent.com",
     "subject": "repo:acme/app:environment:production", "allow": ["hosting:www"]},
    {"name": "www-previews", "issuer": "https://token.actions.githubusercontent.com",
     "subject": "repo:acme/app:pull_request", "allow": ["hosting:www/pr-*"]}
  ]
}
```

- `subject` is the whole `sub` of the job's token. There are no patterns: a pattern that lets
  in one repository too many is a common way to lose control of a deploy. GitHub [says what it
  looks like](https://docs.github.com/en/actions/reference/security/oidc). Repositories
  made since July 2026 have ids in it: `repo:acme@123456/app@456789:environment:production`.
- Give the live site to a GitHub environment that has required reviewers or is limited to
  one branch. The subject of a pull request is the same for each of the repository's.
- `claims` narrows it further: the token must have each of them, with exactly that value,
  such as `"workflow_ref": "acme/app/.github/workflows/deploy.yml@refs/heads/main"`.
- `audience` is what the job asks its CI service to put in the token. Take a name that no
  other environment has, so that a token for staging is no use for production.
- `allow` lists sites: `hosting:www` with all its channels, `hosting:www/staging` for one,
  `hosting:www/pr-*` for those whose names start so. `rollout:function/shop/checkout` lets
  it start, resume and abort rollouts of one target, and a target may end in `*` too
  ([who may start a rollout](rollouts.md#who-may-start-a-rollout)). `config:web` lets it
  [publish a flag set](config.md#publishing-from-ci). [What each of them
  reaches](projects.md#deploy-from-ci) is in one table.

The deploy token lives 10 minutes at most. Its audience is `fb-{project}-{env}#deploy`, so the
Data API, storage, realtime, the Auth API's own endpoints and every other environment refuse
it. Its claim `by` names the job's run.

To see who can deploy, ask the config that the environment runs with:

```sh
kubectl -n fb-acme-prod get configmap acme-prod-auth \
  -o jsonpath='{.data.auth-config\.json}' | flyerbase deployers -
```

It prints each credential, who holds it and what it may do. To take it away from one, delete the
entry and apply the chart: once the Auth API runs with the new config the job gets no more
tokens, and the last one ends within 10 minutes.

[`flyerbase hosting -url`](hosting.md#deploying-from-ci) gets such a token by itself and
deploys sites with it, [`flyerbase config -url`](config.md#publishing-from-ci) publishes flag
sets, and `flyerbase rollout -auth-url` starts rollouts.

## Client agents

A client agent is an agent a person runs themselves, on their own machine
and their own model subscription: Claude Code, Codex, Gemini CLI. It has no
service account, so the person signs it in once with their own token, and
from then on it acts for them:

```sh
curl -s "$AUTH/v1/token" \
  -d grant_type=urn:ietf:params:oauth:grant-type:token-exchange \
  -d subject_token="$MY_FLYERBASE_TOKEN" \
  -d subject_token_type=urn:ietf:params:oauth:token-type:jwt \
  -d requested_token_type=urn:flyerbase:params:oauth:token-type:client-agent \
  -d client_id=claude-code -d model=claude-opus-5-5
```

`flyerbase desk login` makes this exchange for you and keeps the agent's
tokens, renewing them as it goes
([shared problems](problems.md#signing-in-your-own-agent)).

The answer is a 15 minute token and a refresh token for the agent. The token has:

- `sub` = `client:{client_id}:{uid}`, `kind` = `agent`: one agent per person
  and client, so two people's Claude Code are never the same agent;
- `obo` = the person, `obo_roles` their roles, `hops` 1. Rules evaluate the
  agent and then the person, as for any on-behalf-of token
  ([rules](rules.md#agents));
- `scope` = the requested scope within the client's grant, `desk` by default;
- `agent_revision` = the `model` the person declared, or `undeclared` when
  they declared none, since every agent event names a revision. Flyerbase
  cannot check it, since the model runs on the person's own subscription:
  treat it as a label, not evidence.

The refresh token (`grant_type=refresh_token`) gives the agent its next token
and never a user token. Each refresh reads the person again, so a disabled
or deleted person stops their agents at the next refresh, and services that
follow the identity stream refuse the agent's unexpired token within seconds.

Anonymous users can't connect agents, and only a person's own token signs one
in, never an agent's. Independence checks go by person: a person, and
every agent acting for them, count as one (`caller.Principal.Person`), so
nobody verifies or locks their own work or their own agent's. Anyone can make
another anonymous user, which would defeat that.

Clients are listed in the config:

```json
"clients": [
  {"name": "claude-code", "roles": ["contributor"]},
  {"name": "codex", "scopes": ["desk"]},
  {"name": "pinned-claude", "models": ["claude-opus-5-5", "claude-sonnet-5-6"]}
]
```

`name` is lowercase letters, digits and `-`. `scopes` defaults to `["desk"]`.
`models`, if set, limits what a person may declare. Removing a client or
narrowing its scopes takes effect at its agents' next refresh.

### Where your agents are signed in

Each time a person signs a client agent in, that sign-in gets an id, which every refresh
keeps and which the agent's tokens carry as `sid`. So a person can see where their agents
are, and take one machine out without the others:

```sh
curl -s "$AUTH/v1/users/me/agents" -H "Authorization: Bearer $MY_FLYERBASE_TOKEN"
curl -s -X DELETE "$AUTH/v1/users/me/agents/$ID" -H "Authorization: Bearer $MY_FLYERBASE_TOKEN"
```

```json
{"agents": [{"id": "01KF...", "client": "claude-code", "model": "claude-opus-5-6",
             "device": "laptop.local", "signedInAt": "...", "lastUsedAt": "..."}],
 "ended": {"codex": "..."}}
```

- `device` is what the client says its machine is called: the form field `device`, at
  sign-in or at a refresh, up to 64 characters. It can hold somebody's name, so only the
  person whose agent it is gets to see it.
- `lastUsedAt` is when the agent last got a token, to within an hour.
- `ended` says when a sign-in of a client last ended.
- **An ended sign-in** gets no more tokens, and services that follow the identity stream
  refuse the token that it has within seconds, as they do for a
  [disabled user](#live-roles-and-disabled-users). Elsewhere that token lapses within
  15 minutes. What the agent wrote stays. Signing it in again gives it a new sign-in.
- **An agent can end its own sign-in**, with its refresh token at `/v1/revoke`, and
  nobody else's.
- **A sign-in from before this was kept** has no `sid`. It shows from its next refresh on,
  without the day on which it began, and has one from then on. Ending it also ends the
  others of that client that haven't come back since, as nothing tells their tokens apart.
- A person has 200 sign-ins at most. One more ends the one that was used the longest ago.

## Blocking hooks

Configured per hook name. The Auth API POSTs:

```json
{"hook": "beforeUserCreated", "project": "acme", "env": "dev",
 "user": {"uid": "...", "anonymous": true, "email": "...", "emailVerified": true, "displayName": "..."},
 "provider": {"issuer": "...", "sub": "..."}, "upgrading": true,
 "signIn": {"provider": "saml.acme", "sub": "ann@acme.example", "attributes": {"department": "Fireworks"}},
 "ipAddress": "203.0.113.7", "userAgent": "Mozilla/5.0 ..."}
```

`signIn` says [which provider](#which-provider-somebody-came-through) somebody came
through, also if a realm brokers it. To let a company's people in through its own provider only, refuse
any other `signIn.provider` for their addresses.

`ipAddress` is the caller's public address, the last one in `X-Forwarded-For`, which the
[edge](edge.md) sets. It is missing where there is none, such as on your own computer, so a hook that checks it
should refuse then. If a server of yours exchanges the token for somebody, it is the server's. `userAgent` is what the
caller says of their program, at most 512 bytes of it.

A 2xx with an empty body allows. A 2xx with `{"roles": [...], "claims": {...}}`
allows and stores those on the user. `{"deny": "reason"}`, any other status, a
timeout (2 s by default) or a bad body blocks with 403.

| Field of the answer | What it does |
|---|---|
| `roles`, `claims` | Replace the user's roles and custom claims, both of them if one is there. |
| `sessionClaims` | Claims of this sign-in only, at most 2 KiB as JSON. They are among the `claims` of its tokens, also refreshed ones, in place of a user's claim with the same name, and not in the user's record. Only for `beforeUserSignedIn`. |
| `displayName` | The user's name. Later sign-ins leave it as it is. |
| `emailVerified` | `true` says that the address is the user's. |
| `disabled` | `true` blocks the user from now on, this sign-in too. |

A Firebase function made with `beforeUserCreated` or `beforeUserSignedIn`
[runs as such a hook unchanged](../migrate/firebase-bridge/README.md#run-a-blocking-function).

| Hook | Runs |
|---|---|
| `beforeUserCreated` | First sign-in with a provider or an email link, and upgrade of an anonymous user (`upgrading: true`). Not for anonymous sign-in, as in Firebase. |
| `beforeUserSignedIn` | Every sign-in and link. Not on refresh. |

## Identity events

Users live in the project environment's identity stream, `FB_{P}_{E}_AUTH`. The
log is the record: a user is the data of the latest event on its subject.

`email`, `emailVerified` and `displayName` come from the identity provider's token
(`email`, `email_verified`, `name`) at a sign-in or a link, or from an
[import](#importing-users). When the address or the name has changed at the provider, the
next sign-in with that account changes it here too, and `emailVerified` is what the
provider says of the new address. `emailFrom` and `displayNameFrom` name the account that
each came from. Another account of the same person doesn't change them, and what an import
brought stays until a provider has said the same once. `emailVerified` becomes true once a
provider confirms the address that is there, and a later token doesn't take that back. A
user from before this was kept gets it at their next sign-in.

| Subject | Events |
|---|---|
| `fb.{p}.{e}.auth.user.{uid}` | `auth.v1.userCreated`, `.userLinked`, `.userUpdated`, `.userDeleted` |
| `fb.{p}.{e}.auth.signins.{uid}` | `auth.v1.userSignedIn`: when the user signed in, through which provider, and who they are there. The newest 20 of a user are kept. Refreshes and anonymous sign-ins aren't in it. |
| `fb.{p}.{e}.auth.agents.{uid}` | `auth.v1.agentsUpdated`: where the user's agents are signed in. Only the newest event is kept. |
| `fb.{p}.{e}.auth.link.{issuer}.{sub}` | `auth.v1.identityLinked`, written once with an expected sequence of 0. With `unlinked`, the account was [taken off its user](#email-links). The issuer `email` stands for the address of somebody whom a server created or who signed up with a link; its `sub` is a hash. |

The link subject makes one provider account map to one user, even under
concurrent first sign-ins, without a lock or a table.

## Config

`-config` points to a JSON file:

```json
{
  "upstreams": [
    {"issuer": "https://keycloak.example/realms/acme-dev", "audience": "flyerbase-app", "kind": "user"},
    {"issuer": "https://kubernetes.default.svc.cluster.local", "audience": "flyerbase-auth",
     "jwksUrl": "https://kubernetes.default.svc/openid/v1/jwks", "kind": "workload",
     "caFile": "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt",
     "tokenFile": "/var/run/secrets/kubernetes.io/serviceaccount/token"}
  ],
  "agents": [
    {"name": "flyer-extractor", "revision": "extractor-r1",
     "workload": "system:serviceaccount:flyers:extractor",
     "scopes": ["flyers:read", "events:write"]}
  ],
  "workloads": [
    {"name": "publisher", "workload": "system:serviceaccount:flyers:publisher", "roles": ["publisher"]}
  ],
  "clients": [{"name": "claude-code"}],
  "hooks": {"beforeUserCreated": "http://before-created.acme-dev.svc"},
  "maxHops": 4
}
```

Service account tokens should be projected with audience `flyerbase-auth`. The
cluster's JWKS endpoint needs the Auth API to be allowed to read it (the
`system:service-account-issuer-discovery` role, which every service account has
by default) over the API server's own CA: `caFile` is the CA bundle to trust and
`tokenFile` a bearer token, read again on each fetch. Both are optional, for
issuers whose keys are public. Agents are listed here until the
`Agent` resource and its controller exist.

The chart puts the files of the Secret `auth.filesSecret` into `/secrets`, for
settings that name a file, such as `clientSecretFile` and `passwordFile`.

Flags: `-addr`, `-nats`, `-project`, `-env`, `-issuer`, `-keys` (a directory of
P-256 PEM keys; without it an in-memory key is generated, for development only),
`-config`, `-ttl`, `-refresh-ttl`, `-hook-timeout`, `-replicas`, `-cors-origins` (comma-separated
browser origins allowed to call the API directly, such as a web app's origin).

### Keeping upstream uids

An upstream with `"preserveSubject": true` (kind `user` only) creates each new
user under the token's `sub` instead of a new uid. That is for a migration from
Firebase Authentication, so documents, rules and storage paths that name a
Firebase uid keep working:

```json
{"issuer": "https://securetoken.google.com/acme-prod", "audience": "acme-prod",
 "kind": "user", "preserveSubject": true}
```

- The `sub` must be at most 128 characters with no `/`, else 400.
- The user is written before the provider link is claimed. If the uid already
  belongs to a user without this link, such as another preserving upstream with
  the same `sub`, sign-in fails with 409 `uid_already_in_use` and nothing is
  linked.
- A Firebase token whose `firebase.sign_in_provider` is `anonymous` creates an
  anonymous user. When a later token for the same `sub` is not anonymous (the
  user linked a provider in Firebase), the user is marked upgraded.
- A token of somebody in an Identity Platform tenant is refused with 401, with or
  without `preserveSubject`: a tenant's people aren't the project's own.
- Other upstreams are unchanged: their first sign-in mints a new uid.

### Calling services with Firebase ID tokens

An app that keeps Firebase Authentication can send its Firebase ID token
straight to the Data API, realtime gateway, Storage API, messaging and config
(`flyerbase-data`, `-realtime`, `-storage`, `-messaging`, `-config`; they share
the flags below), with no exchange at the Auth API first. That is what an unchanged Firebase SDK does against the
Firestore-compatible endpoint. Start the service with
`-firebase-project=<Firebase project id>` (it needs `-issuer` too, since
Flyerbase tokens keep working). The service then verifies the token the way
Firebase documents for verifying ID tokens without the Admin SDK: RS256 with
one of Google's securetoken keys, `aud` the project id, `iss`
`https://securetoken.google.com/<project id>`, `exp` in the future, `iat` and
`auth_time` in the past, and a `sub` of 1 to 128 characters. A token of somebody
in an Identity Platform tenant is refused, unless you [let that tenant
in](#people-in-a-tenant).

The caller is the same principal a Flyerbase token for that user gives:

- The uid is the Flyerbase user the Auth API linked to that Firebase identity.
  Without a link yet it is the Firebase uid, which is the uid a `preserveSubject`
  upstream gives that user on first sign-in, so use `preserveSubject` for the
  Firebase upstream: then the uid never changes.
- `firebase.sign_in_provider` `anonymous` makes an anonymous caller.
- Roles come from a `roles` custom claim (a list of strings) and are then
  replaced by the user's live roles, and a disabled or deleted user is refused,
  as for Flyerbase tokens ([live roles](#live-roles-and-disabled-users)).
- For rules, the user entity also carries `uid`, the Firebase uid as the app
  sees it, and `token`, the whole verified payload (`email`, `email_verified`,
  `firebase`, custom claims), which is what Firestore Security Rules call
  `request.auth.uid` and `request.auth.token`. For a Flyerbase token, `uid` is
  the sub and `token` has [the same facts](#facts-about-the-user). Rulesets that don't declare them never
  see them.

`-firebase-jwks` replaces Google's key URL, for tests. Realtime accepts the
token in the WebSocket auth message too.

To let these tokens through the edge as well, add the `deploy/gateway/firebase`
component ([edge](edge.md#tokens)).

#### People in a tenant

If people sign in to tenants of Google's Identity Platform, name the tenants whose
people may come in, on each of the services above:

```sh
flyerbase-data -issuer https://auth.example.com -firebase-project acme-prod \
  -firebase-tenants shop-a1b2c,depot-d3e4f
```

- The tenant is the one that Google signed, `firebase.tenant` in the token. Somebody
  from another tenant is refused. People who sign in to the project itself still come
  in, unless you add `-require-firebase-tenant`.
- Two tenants can each have somebody with the same uid, and so can the project. To
  Flyerbase they are different people: `UID` of the tenant `shop-a1b2c` is
  `shop-a1b2c.UID` in events, in live roles, and where somebody is disabled or signed
  out. Use that id with the Auth API too. Links that the Auth API keeps are of the
  project's own people and never count for somebody of a tenant.
- Somebody of the project whose own id begins like that of a listed tenant's people,
  such as `shop-a1b2c.ana`, is refused.
- A service doesn't start if a name in the list is empty, is there twice or has other
  characters than letters, digits and hyphens (so no spaces next to a comma), or if a
  flag lacks what it needs: `-firebase-tenants` needs `-firebase-project`, and
  `-require-firebase-tenant` needs `-firebase-tenants`.

**Your rules have to check the tenant themselves**, as with Firestore. They see
`request.auth.uid` as Firebase has it, without the tenant, so a rule that only
compares the uid lets in the namesake from another tenant:

```text
match /tenants/{tenant}/profiles/{uid} {
  allow read, write: if request.auth.token.firebase.tenant == tenant
    && request.auth.uid == uid;
}
```

In Cedar the uid is `principal.uid` and the tenant `principal.token.firebase.tenant`.

#### App Check

With `-firebase-app-check=<Firebase project number>` (the number, not the id),
the same services verify the Firebase App Check token that Firebase SDKs
send in the `X-Firebase-AppCheck` header: RS256 with one of Google's App Check
keys, `iss` `https://firebaseappcheck.googleapis.com/<project number>`, `aud`
containing `projects/<project number>`, and `exp`. The app id it proves goes to
rules as the `app` property of the `User` and `Guest` entities (`""` without a
token), so a ruleset can require a registered app. A bad App Check token gets
401. A missing one is allowed unless `-require-app-check` is set, which is
Firebase's "enforce" mode. App Check is read from request headers, so an
in-band WebSocket auth message carries none; the WebSocket upgrade request is
where to send it. `-app-check-jwks` replaces the key URL, for tests.

### Looking after users

To see who somebody is, block them or change their roles, without a token or the
[admin endpoints](#endpoints):

```sh
flyerbase users show ana@example.com -project acme -env prod
flyerbase users disable ana@example.com -project acme -env prod
flyerbase users enable ana@example.com -project acme -env prod
flyerbase users roles ana@example.com approver editor -project acme -env prod
flyerbase users roles ana@example.com -none -project acme -env prod
```

`show` prints the person:

```text
id       u1
name     Ana Costa
email    Ana@example.com
sign-in  Google
roles    approver, editor
blocked  no
since    2026-03-01T09:30:00Z
```

- A person is named by their id, or by the email address that they have now, in
  which capital letters don't matter. An id counts before an address. If several
  people have the address, the command fails with their ids and changes nobody.
- `roles` sets exactly the roles that you name and keeps everything else, custom
  claims included. Taking all of them away needs `-none`. A
  [blocking hook](#blocking-hooks) that sets roles can set them anew at the next
  sign-in.
- A change is one `auth.v1.userUpdated` event, as from `accounts:setClaims` and
  `accounts:setDisabled`, so it takes effect
  [within seconds](#live-roles-and-disabled-users). If the person is as you want
  them already, there is none.
- The event's `operator` says who ran the command, and `flyerbase changes` lists all
  such changes ([who made a change](security-controls.md#record-of-administrative-actions)).
- If somebody else changes the person at the same time, the command does its
  change on top of theirs.
- Like the import, the commands talk to the environment's `FB_{P}_{E}_AUTH` stream
  over NATS (`-nats`). To find an address they read every user's latest event.

To see who your people are, list them:

```sh
flyerbase users list -project acme -env prod
flyerbase users list -role admin -project acme -env prod
flyerbase users list -role admin -blocked -project acme -env prod
flyerbase users list -count -project acme -env prod
```

```text
u1  Ana@example.com  approver, editor  -
u2  bo@example.com   admin             blocked
u3  -                -                 -
```

- A line has somebody's id, email address and roles, and `blocked` if they are. What
  they don't have is `-`. The lines are in the order of the ids, byte by byte.
- `-role` shows only the people who have exactly this role, and `-blocked` only those
  who are blocked. With both, somebody has to be both.
- It shows 100 people, or as many as `-limit` says. If there are more, the error output
  says so, with the last id that was shown: `-after` with this id shows those who come
  behind it.
- `-count` prints only how many people there are. With `-role` and `-blocked` it counts
  just those.
- `-json` prints an object per person, one per line, with `id`, `email`, `roles` and
  `blocked`.
- Whoever was deleted isn't there. The command reads everybody's latest event and
  changes nobody. If one can't be read, it fails rather than leave somebody out.

### Importing users

`flyerbase users import` creates users with the uids, emails, provider links
and custom claims from a Firebase Auth export, so an identity provider can
change without anyone signing up again:

```sh
firebase auth:export users.json --format=json --project acme-prod
flyerbase users import users.json -firebase-project acme-prod -project acme -env prod -dry-run
flyerbase users import users.json -firebase-project acme-prod -project acme -env prod
```

- Each user is linked to `https://securetoken.google.com/{firebase-project}`
  under their uid, so a `preserveSubject` sign-in finds them. `google.com` and
  `apple.com` providers are linked under `https://accounts.google.com` and
  `https://appleid.apple.com` with the provider's `rawId`, and a phone number under
  `phone`, for [signing in with it](#phone-numbers). Other providers
  (password, facebook.com and so on) are counted and left out.
- The CLI's file names no provider for a phone number or a password. The import
  takes the number from `phoneNumber`, and somebody with a password hash, or with an address
  and no provider, as a user with a password. A number that the file has twice, which Firebase
  doesn't allow, is linked to nobody.
- **OIDC and SAML accounts aren't in the CLI's file at all.** If you have such people, let
  [the bridge write the file](../migrate/firebase-bridge/README.md#export-the-users), which
  reads them through the Admin SDK. Otherwise the import can't link them, and they are
  somebody new when they [sign in through a realm](#into-a-keycloak-realm).
- `customAttributes` become `claims`, except a `roles` array of strings, which
  becomes `roles`. `email`, `emailVerified`, `displayName`, `disabled` and
  `createdAt` are kept. A user with no email, phone or provider is anonymous.
- It is idempotent. An existing user, including one who already signed in
  through the seam, is merged: links are added, and the export's profile,
  roles, claims and disabled flag win. Nothing is written for an unchanged
  user. Created users get `auth.v1.userCreated`, changed ones
  `auth.v1.userUpdated`. No [function for new users](functions.md#users) runs for them.
- With `-keep-access`, the access of people who are here already stays as it
  is: whether they are blocked, their roles and their other claims. The rest is
  brought up to date as without it, and people who are new come in as the
  export has them. Use it once you have blocked somebody or set roles here.
- It says whose access it changes, right after the counts, with and without
  `-dry-run`. So look with `-dry-run` first:

  ```text
  would import: 1 created, 3 updated, 4 unchanged, 0 conflicts
    access u1: blocked
    access u2: let back in; roles admin, editor -> none
    access u3: roles none -> editor; other claims
  ```

  With `-json` that is the list `access`, with `uid` and what becomes different:
  `disabled`, `roles` with `from` and `to`, and `claims`, which is `true`.
- Whoever was deleted here is left out, with nothing written about them, however
  far their erasure is: an import never brings anybody back. It names them and
  goes on with the rest, and they are neither conflicts nor an error:

  ```text
  imported: 1 created, 3 updated, 4 unchanged, 0 conflicts
  deleted people not imported: 2 (an import never brings anybody back)
    deleted u5
    deleted u8
  ```

  With `-json` that is the list `deleted`, with their uids. It is `[]` if there
  are none.
- A user is skipped as a conflict, with nothing written, when one of their
  links belongs to another user or the uid is not valid. The command exits
  non-zero when any user was skipped. If another user gets the link only while
  the import is writing, it names the conflict all the same, but the user's
  record is there by then.
- If somebody signs in, is changed or is deleted while the import is at work on
  them, it reads them again and decides anew.
- With `-realm`, the users keep their uids when a Keycloak realm signs them in
  from now on ([below](#into-a-keycloak-realm)).
- Password hashes are left out and counted. Those users keep signing in through
  Firebase until the identity cutover, which can carry the passwords over
  ([below](#into-a-keycloak-realm)).

It writes to the environment's `FB_{P}_{E}_AUTH` stream over NATS, which the
Auth API must already have created.

#### Into a Keycloak realm

The Auth API knows a user by the issuer and subject of the token they bring.
A realm's tokens carry the realm's own id for a user, so somebody who signs in
through it for the first time would be a new user. With `-realm` the import
decides those ids, links them, and writes the users with these ids for the
realm to load:

```sh
flyerbase users import users.json -firebase-project acme-prod -project acme -env prod \
  -realm https://id.example.com/realms/acme \
  -realm-provider google.com=google -realm-provider saml.acme=acme \
  -realm-users realm-users.json
kcadm.sh create partialImport -r acme -f realm-users.json -o > loaded.json
```

- `-realm` is the `iss` of the realm's tokens, and has to be a `user` upstream
  without `preserveSubject`.
- `-realm-provider` names a Firebase provider's alias in the realm. The alias
  has to be the same provider with the same client, app or entity id: Apple and
  Facebook give each app or team other ids for the same people, and those
  wouldn't match.
- **The import goes first.** Whoever signs in through a realm that knows them
  before the import has run is a new user.
- Users with an email address are loaded too if they had only a password, an
  email link or a provider without an alias. With `-realm-passwords` the file has
  their Firebase password hashes too, and they keep their passwords if the
  Auth API is [set up for it](#email-and-password). The report says how many do, and
  names whose hash can't be used and why: the export has none, because whoever made
  it lacked the permission `firebaseauth.configs.getHashConfig`, or the hash isn't
  Firebase's own, because it was brought there from another system. The others have
  no password there, so
  they set one with [a link sent by email](#a-forgotten-password), or confirm by
  email, on Keycloak's own page, that a provider account with their address is theirs.
  The realm must be able to send email for the second.
- The report names, by provider, who had one without an alias, and who has no
  way into the realm at all: no email address and no provider it has, such as
  people who only used a phone number. Those sign in with [their number](#phone-numbers) at the Auth API. Anonymous users aren't loaded. They go on
  with the session that they have.
- Nobody is found by their address here. Somebody else with the same one gets
  a user of their own. In the realm, leave Keycloak's "first broker login" flow
  as it is, which asks for proof before it joins two accounts with one address,
  and turn on `trustEmail` only for providers that verify addresses.
- Both steps can be repeated. The ids are the same each time, and Keycloak skips
  users that it has. If it skips somebody who came in another way, with another id,
  their link leads nowhere. This names them:

  ```sh
  jq -r --slurpfile ours realm-users.json '[$ours[0].users[].id] as $ids |
    .results[] | select(.id as $id | $ids | index($id) | not) | .resourceName' loaded.json
  ```

  Delete them in the realm and load the file again.
- A password that somebody changes in Firebase after the export isn't carried over
  by a second one, since Keycloak skips users that it has. So export for the last
  time once nobody signs in through Firebase any more, or set these passwords anew.
- The file has names and addresses in it, and perhaps password hashes. Delete it
  afterwards.

### Exporting users, and restoring them

`flyerbase users export` writes every user to a file, and `flyerbase users import`
brings them back, also into an empty environment:

```sh
flyerbase users export users-2026-12-30.jsonl -project acme -env prod
flyerbase users import users-2026-12-30.jsonl -project acme -env prod -dry-run
flyerbase users import users-2026-12-30.jsonl -project acme -env prod
```

With the archive on, the accounts are already in its
[copies of the streams](archive.md#everything-else-in-nats), and
[restoring those](operations.md#all-nats-volumes-lost) is the way back after a loss of
NATS. The export is a second copy that needs neither the bucket nor JetStream to be
read, and that can go into another environment.

- **What is in it.** A line of JSON for each user with their whole record: uid, address,
  whether it is verified, name, provider links, roles, custom claims, whether they are
  blocked, when they were made and when they were last signed out everywhere. Anonymous
  users are there too. Whoever was deleted isn't. Passwords aren't: the identity provider
  has them. Neither are the devices where people's agents are signed in, nor ways to sign
  in that were [taken off](#email-links) an account.
- **While people sign in.** The export reads the newest event about each user and blocks
  nobody. Somebody who changes meanwhile has a second line, and the last one counts.
- **A whole file or none.** The file appears when it is complete, and only its owner can
  read it. `-` writes to the standard output. Its last line says how many there are, and
  the import refuses a file without it or with a line missing.
- **Into an environment with users**, the import does what it does with a
  [Firebase export](#importing-users): the file wins, `-keep-access` leaves blocks, roles and
  claims as they are, and somebody who was deleted there doesn't come back. A user who
  was signed out everywhere stays so.

To run it on a schedule, use whatever runs your other backups, from where NATS can be
reached. The command ends with an error if anything is missing. The file has addresses
in it, so encrypt it, and keep it for
[less than 30 days](erasure.md#after-restoring-a-backup).

**Restoring, in this order:**

1. Restore the identity provider's own backup, for Keycloak
   [as here](operations.md#the-identity-providers-database-lost). A user is found by the
   provider's id for them, so without it people come back as somebody new. Take
   both backups close together: whoever signed up between them is only in one, and becomes
   a new user.
2. Start the Auth API once, so that it makes the stream. Keep people out until the
   import is done, for example with the edge's route off. Whoever signs in before it
   gets a new uid, and is then a conflict in the import.
3. Run the import, first with `-dry-run`.
4. Erase again whoever was erased since the export
   ([erasure](erasure.md#after-restoring-a-backup)): the file still has them. If the
   requests were lost with NATS too, take the list from your own records.
5. People whose sessions the old signing keys made go on with them if the Auth API has the
   same keys. Otherwise they sign in again, with the same uid.

### Exporting users for Firebase

With `-firebase-project`, the export is a file for `firebase auth:import`: the users who are
new to that Firebase project, or differ there. The migration guide has
[the whole way back](migrating-from-firebase.md#going-back-to-firebase-authentication).

```sh
firebase auth:export now.json --format=json --project acme-prod
flyerbase users export back.json -firebase-project acme-prod -firebase-users now.json \
  -project acme -env prod -realm https://id.example.com/realms/acme \
  -realm-provider google.com=google -realm-client flyerbase-auth -realm-secret-file secret
```

- **What is in it.** The uid, address, name, phone number, whether they are blocked, claims,
  with the roles as the claim `roles`, and accounts at the providers that `auth:import` knows:
  Google, Apple, Facebook, GitHub, Microsoft, Twitter, LinkedIn, Yahoo and two for games.
- **`-firebase-users`** is the project's own export of now, and has to be there. Firebase's
  import replaces a user as a whole. So what only Firebase has is taken from this file:
  the password's hash, the photo, second factors, and accounts that Flyerbase doesn't know of.
  Who is the same in both stays out of the new file.
- **Whoever was signed out everywhere** here comes without their old password and without
  accounts that only Firebase knows. [Changing a password](#email-and-password) signs people
  out, and the old one must not work again. A password changed on one of Keycloak's own pages
  isn't seen. If your realm offers those, remove `passwordHash` from `now.json` for the people
  concerned.
- **`-realm`** asks the realm which accounts people sign in with there, such as Google.
  The client needs what [passwords](#email-and-password) need. Without it, whoever
  signed up through the realm comes with their address only.
- **It says what doesn't come along**: who needs a new password or a link by email, whose
  accounts were left out, who has no way in, and who was deleted here and is still in Firebase.
  Users whom Firebase wouldn't take aren't in the file, with the reason: more
  than 1000 bytes of claims, a claim with a reserved name such as `sub`, or an address that
  two have. The command then ends with an error, and the file is there for the others. `-json`
  prints the report as an object.

## Function revisions

With `-function-revisions`, the Auth API puts the revision of the calling pod
in a workload token. A projected service account token names its pod in the
`kubernetes.io` claim (namespace, pod name and uid); the Auth API reads that
pod from the Kubernetes API, checks the uid, and copies its
`serving.knative.dev/revision` label into `function_revision`. The function
never says which revision it is, so a bad revision cannot hide its writes. A
pod that is gone or was replaced gets no token (401). Tokens without a pod
claim, and pods without the label, get no revision.

The Auth API's service account needs `get` on pods in the function
namespaces:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: flyerbase-auth-pods
rules:
  - apiGroups: [""]
    resources: [pods]
    verbs: [get]
---
# One RoleBinding per function namespace, to the Auth API's service account.
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: flyerbase-auth-pods
  namespace: fb-demo-dev
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: flyerbase-auth-pods}
subjects:
  - {kind: ServiceAccount, name: auth-api, namespace: identity}
```

Answers are cached by pod uid, since a pod's revision never changes.

The hosted demo runs with it on: `deploy/identity/auth-pods.yaml` gives the
Auth API its own service account and the ClusterRole, and
`deploy/demo/auth-pods.yaml` binds it in `fb-demo-dev`. Everywhere else it
is off unless you pass the flag.
