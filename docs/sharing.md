# Sharing a collection with another project

A project environment can let another project environment read one of its
top-level collections. Nothing is copied. The other project's callers read
the owner's data in place, through the owner's Data API and realtime
gateway, and the owner's rules still decide every read.
[ADR-0019](adr/0019-cross-project-sharing.md) has the design. This page shows
how to use it.

A share is read-only. To let another project write, have it call a function
of yours that writes on its behalf.

## Granting a share (the owner)

Add the share to your environment's chart values:

```yaml
data:
  types:
    products: Product

shares:
  - name: catalog-for-storefront      # lowercase letters, digits and dashes
    collection: products              # one top-level collection
    to:
      - project: storefront
        env: prod
        issuer: https://auth.flyer-base.com   # their Auth API's issuer
        # audience: fb-storefront-prod        # default fb-{project}-{env}
        # jwks: https://...                   # default {issuer}/.well-known/jwks.json
    principals: [user, workload]      # default [user]; also anonymous, agent
    when: 'resource.published == true'   # optional Cedar condition on the document
    expires: "2027-06-30T00:00:00Z"   # optional, quoted
```

The chart renders the shares into one ConfigMap and gives it to the Data
API, the realtime gateway and the rules engine as `-shares`. Each share's
`type` defaults to its collection's entry in `data.types`. A share with
`when` needs one.

Only people who can change these values can grant a share, so a share gets
the same review as your rules, and its history is in Git.

### What the grantee can do

These callers can read documents directly in the collection, query it,
aggregate over it, search it and listen to it:

- callers of the named project environment
- whose kind the share lists
- before `expires`

Everything else is refused with 403 before the rules are asked. That
covers writes, batches, transactions, subcollections, collection group
queries and your other collections.

Each read the gate lets through is decided by your rules. The rules engine
adds one permit per share, with the id `share:{name}`, and your forbids
still apply. For how the permit is written and how it combines with your
policies, see [rules](rules.md#shared-collections). A caller from the other
project is a `SharedPrincipal` with the id `{project}/{env}/{kind}/{sub}`
and no roles. It can never match one of your users. Any permit of yours
that admits every principal, such as a public read, admits it too.

Reads by the grantee carry your collection's governance labels in the
`Flyerbase-Governance` header, so code that copies the data can see what it
is copying.

### Revoking a share

Delete the share from the values, or let it pass `expires`, and roll out.
Kubernetes updates the ConfigMap in the running pods within a minute or so,
and the services reload it every `-shares-interval` (10 s by default).

- **New requests** with the grantee's tokens are refused. They get 401 once
  no share names the grantee, and 403 once no share covers the collection.
- **Open listeners** end with an `error` event of status 403 on their next
  heartbeat (15 s by default).

The grantee's tokens are not revoked. Your services simply stop accepting
them.

### Erasure

Shared data has one copy, yours, so [erasure](erasure.md) needs no extra
step. An erased document is gone for the grantee on its next read, and
listeners receive the erasure as a removal. A copy the grantee writes into
its own project is the grantee's to erase.

## Reading shared data (the grantee)

Point an SDK at the owner's URLs and give it your own token source.

### Go

```go
catalog := flyerbase.New("https://api.catalog.example", myTokens,
    flyerbase.WithRealtimeURL("https://api.catalog.example"))
page, err := catalog.Collection("products").
    Where(flyerbase.Where("published", "==", true)).Limit(20).Get(ctx)
```

### Web

```ts
const catalog = new Flyerbase({ url: "https://api.catalog.example", token: () => auth.idToken() });
```

Use a separate client for each project you read from. A write through it
fails with 403 (`flyerbase.ErrPermissionDenied` in Go).
