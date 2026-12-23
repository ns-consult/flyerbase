# ADR-0019: Cross-project sharing as read-only grants held by the owning project

| | |
|---|---|
| Status | Proposed |
| Date | 2026-12-23 |
| Deciders | Backlog routine (draft), Nick to accept |
| Issue | #424 |

## Context

Every project environment is closed today. It has its own commit log, its own
projection, its own rules and its own token audience, `fb-{project}-{env}`
([spec](../architecture/spec.md) sections 8 and 13). The phase 6 roadmap
asks for cross-project sharing: project B reads a collection that project A
owns, without A copying data into B.

Four questions decide the design.

1. Who can grant access?
2. How do A's rules apply to B's callers?
3. How does erasure reach shared data?
4. How is a grant revoked?

The constraints:

- **The rules engine decides.** Nothing else makes an access decision (spec
  section 8). A grant cannot be a bypass around A's rules.
- **Identities from two realms can collide.** A user id is only unique inside
  its realm. If B's `alice` reached A's rules as `User::"alice"`, she would
  match A's own `alice` in every owner check. Translated Firestore rules
  compare `request.auth.uid` the same way.
- **Roles are local.** `admin` in B means nothing in A.
- **The data already lives in A.** That is the point of sharing: one copy, so
  no second store to erase from or keep in sync.

## Decision

A project shares a collection by listing a **share** in its own
configuration. A share is a read-only grant to named project environments. A's
Data API and realtime gateway accept the grantee's tokens on that collection
only. A's rules engine evaluates those callers as a distinct principal type,
under a permit that the share generates and every forbid A already has.

### 1. Who grants: the owner, in the owner's configuration

A share lives in A's environment values, beside `data.types` and the other
settings of A's deployment. It reaches the Data API, the realtime gateway and
the rules engine as a `-shares` file.

```yaml
shares:
  - name: catalog-for-storefront
    collection: products          # a top-level collection; its subcollections are not shared
    to:
      - project: storefront
        env: prod
        issuer: https://auth.flyer-base.com   # B's Auth API
        audience: fb-storefront-prod          # B's token audience
    principals: [user, workload]  # which kinds of B's callers; agents and anonymous only if listed
    when: 'resource.published == true'   # optional Cedar condition on the shared document
    expires: 2027-06-30T00:00:00Z         # optional
```

- **Granting.** Only whoever can change A's configuration can grant. That is
  the same people and review path as A's rules, and the history is in Git.
- **Accepting.** B needs no change in its own project to use the grant. B's
  callers send their usual B token to A's Data API URL. A grant names B
  explicitly, so B cannot claim one.
- **Reads only.** A grant allows get, list, collection queries, listeners and
  search on the collection. It never allows a create, update, delete, batch
  or transaction, whatever A's rules say. A shares data, not write access.
- **Shared alone.** A grant names one top-level collection. Subcollections and
  collection group queries that reach outside it need grants of their own.

### 2. How rules apply: a separate principal type, behind A's forbids

A token from a share's issuer and audience becomes a **`SharedPrincipal`**,
never a `User`, `Workload` or `Agent`.

```cedar
entity SharedPrincipal = {
  project: String,      // "storefront"
  env: String,          // "prod"
  kind: String,         // "user", "workload", "agent" or "anonymous"
  share: String,        // the share that admitted it
};
```

- **Ids cannot collide.** Its id is `{project}/{env}/{kind}/{sub}`. That id is
  also what `request.auth.uid` reads in translated Firestore rules, so it never
  equals one of A's own uids.
- **No roles.** B's roles and custom claims are dropped.
- **The generated permit.** The rules engine adds one permit per share. It
  covers the get and list actions on the collection's entity type, for a
  `SharedPrincipal` whose project, env, kind and share match. It is guarded by
  the share's `when` and `expires`:

  ```cedar
  @id("share:catalog-for-storefront")
  permit (principal is SharedPrincipal, action in [Action::"get", Action::"list"], resource is Product)
  when {
    principal.share == "catalog-for-storefront" &&
    principal.project == "storefront" && principal.env == "prod" &&
    ["user", "workload"].contains(principal.kind) &&
    context.now < datetime("2027-06-30T00:00:00Z") &&
    resource.published == true
  };
  ```

  The share's name is in the policy id, so reasons and the decision log show
  which grant allowed a read.
- **A's forbids still win.** Every forbid in A's ruleset applies to shared
  callers like anyone else. For example, `forbid ... when
  { resource.sensitivity == "restricted" }` keeps restricted documents
  private even inside a shared collection.
- **The schema.** The engine adds the `SharedPrincipal` type and the generated
  permits to A's ruleset at load, then validates them together in strict mode.
  A `when` that names a field A's schema lacks fails at load, like any other
  rule, and the live ruleset keeps serving.
- **Queries.** Queries plan the generated permit into a filter, like any
  permit ([rules as query filters](../rules.md#plans-rules-as-query-filters)).
  A `when` that cannot translate is refused when the share loads, not
  silently dropped. Leaving it out would widen the share.

### 3. Erasure: one copy, so A's erasure covers it

- **Live reads see the erasure.** B reads A's projection live and keeps no
  copy, so a document that A erases ([ADR-0014](0014-erasure.md)) is gone for
  B on its next read. A listener on the shared collection receives the
  `document.v1.erased` event as a removal, exactly as A's own listeners do.
  The web SDK's offline cache records that removal for the documents it
  listened to.
- **What B stores is B's.** A function in B that writes shared data into B's
  own database makes a copy that A's erasure cannot reach. Docs say so. A
  share has no setting that pretends otherwise. A's governance labels
  (sensitivity and purpose, [contracts](../contracts.md)) are returned on
  shared reads in a `Flyerbase-Governance` header, so B's code can see what
  it is copying.
- **What A holds about B's callers.** A's decision log records the shared
  principal's id, a reference and not attribute values, like every decision.
  Today no stream retains the decision subject, so nothing is kept to
  erase. If a decision log store is added and keeps entries past the 30-day
  window, an erasure in B for one of its users has to reach A's entries too
  (Reopen condition).
- **No events cross.** Reads write nothing, so no event in A carries B's data.
  Triggers in B on A's collection are out of scope.

### 4. Revoking: remove the share, and it takes effect in seconds

- **Removing a grant.** Delete the share from A's configuration, or let it
  pass `expires`. The services reload the `-shares` file the way the rules
  engine already reloads its ruleset: it polls, and also reloads on SIGHUP.
- **The next request fails.** A token from an issuer and audience no share
  names fails verification with 401. A token whose share no longer covers the
  collection gets 403.
- **Open listeners close.** The realtime gateway closes listeners that a
  removed share admitted, with a permission-denied error. A change to a
  share's `when` is a new ruleset revision, so the gateway's existing resync
  on a rules change sends removals for documents that left the view.
- **No token revocation.** B's tokens stay valid in B. A simply stops
  accepting them, so a revoked grant needs nothing from B.
- **Expiry needs no deploy.** `expires` is enforced on every request, in the
  generated permit and in the gate before the rules.

## Alternatives considered

- **Copy A's data into B (a bridge or a function).** This is simple and
  works across clusters. But it puts a second copy outside A's erasure, rules
  and revocation, and keeping the copy fresh is a sync problem the migration
  bridge already shows is hard. It is still the answer when B needs to write.
- **Token exchange: B's callers trade their token for an A token.** This
  would give A ordinary `User` principals, and with them the id collision and
  role problems the decision avoids. It would also make A's Auth API mint
  identities for people A never signed up.
- **B's Data API proxies reads to A.** B's clients would talk to one URL. But
  B's API would have to forward identities that A then trusts, which is the
  same trust as the decision with one more hop and one more place to get it
  wrong. It can be added later as convenience routing in the edge.
- **A grant that skips A's rules.** This is easier to explain. It breaks the
  one-decision-point principle, and A's forbids, such as restricted documents,
  would stop applying.
- **A `Share` custom resource and controller now.** The spec lists
  resources, but projects are configured through the env chart's values
  today. A values entry rendered to a file needs no controller. A resource can
  generate the same file later without changing the services.

## Consequences

- **Easier.** One copy of shared data, revocation in seconds, erasure that
  needs no extra step, and every shared read in A's decision log under the
  share's name.
- **Harder.** A's Data API and realtime gateway must verify tokens from more
  than one issuer and audience. A's rulesets gain a principal type their
  authors did not write. Within one cluster, B reaches A's URL directly.
  Across clusters, A's URL must be reachable from B, which is a
  multi-cluster question ([#426](https://github.com/ns-consult/flyerbase/issues/426)).
- **Build, in small PRs:**
  1. `internal/caller`: verify the tokens a share names as `SharedPrincipal`s,
     plus the `-shares` file format and its loader.
  2. Data API: the read-only gate before the rules, and the governance
     header.
  3. Rules engine: add the `SharedPrincipal` type and the generated permits,
     validated with A's ruleset, with query planning.
  4. Realtime gateway: accept shared tokens on listeners, and close them when
     a share goes.
  5. Env chart: render `shares` to the file for all three services, plus
     docs/sharing.md, and the Go and web SDKs pointed at a second project's
     URL.

## Reopen condition

Revisit the following, when their evidence appears:

- **Writes.** If grantees need to write to shared data, design a separate
  write grant with its own events. Don't widen this one.
- **Decision log retention.** If a decision log store keeps A's entries
  past 30 days, B's erasure has to reach A's entries for its users.
- **Many grantees.** If hand-written shares per project environment become
  the bottleneck, a `Share` resource, or a grant to an organization rather
  than a named project, would take their place.
