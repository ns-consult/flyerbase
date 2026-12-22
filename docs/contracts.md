# Data product contracts

A `Contract` declares one data product once: its schema, where it is stored,
how long its history matters, which surfaces serve it and how it is governed.
The small resources underneath (collection types, composite indexes, vector
specs, rules files) are generated from it and stay readable. This is item 1 of
[agents.md section 8](architecture/agents.md#8-the-mesh-of-meshes-lens) and
issue #242. Code lives in [`internal/contract`](../internal/contract).

```yaml
apiVersion: flyerbase.dev/v1alpha1
kind: Contract
metadata: { name: tickets }
spec:
  owner: support-team
  schema: { ref: tickets.schema.json, compatibility: backward }
  storage:
    collection: tickets
    entityType: Ticket
    indexes:
      - [status, createdAt desc]
  events: { replay: true, retention: 90d }
  serving:
    api: true
    realtime: true
    mcp: true
    search: { fields: [title, body], model: embed, dimensions: 768 }
  governance: { rules: tickets.cedar, lineage: required, audit: required }
  metadata: { sensitivity: internal, purpose: [support], context: customer-support }
```

The full example, with its schema and rules file, is in
[`internal/contract/testdata/tickets`](../internal/contract/testdata/tickets),
and what it generates is
[`tickets.golden.yaml`](../internal/contract/testdata/tickets.golden.yaml).

## What each field generates

| Field | Generated `flyerbase-env` values |
|---|---|
| `storage.collection`, `storage.entityType` | `data.types.{collection}: {entityType}`, when any surface serves the collection. A collection with no type stays closed. |
| `storage.indexes` | `data.indexes`, in `firestore.indexes.json` format ([Data API queries](data-api.md#queries)). A field may be followed by `desc`, as in `createdAt desc`. |
| `serving.api` | The collection type above. |
| `serving.realtime` | `realtime.enabled: true` |
| `serving.mcp` | `tools.enabled: true`, which serves the platform data tools over MCP ([agents](agents.md)). |
| `serving.search` | `vectors.specs` entry, `vectors.enabled` and `modelgw.enabled`. The model must be one of `modelgw.models`. |
| `serving.analytics` | `archive.enabled: true` ([archive](archive.md)). |
| `governance.rules` | `rules.files.{name}.cedar`, the file's content. The release still supplies the `.cedarschema`. |
| `schema.ref` | Nothing yet. The file must be a valid JSON Schema, and index and search fields must be among its properties. |
| `events`, `governance.lineage`, `governance.audit` | Nothing yet. The CLI prints a note for each. |
| `metadata.sensitivity`, `metadata.purpose` | `data.governance.{collection}`. `flyerbase-data -governance` stamps them on every document event of the collection: the sensitivity only ever rises (an event caused by something more sensitive keeps that level), and the purposes go in the `purpose` attribute, comma separated. Both are also recorded under `x-contracts`. A `personal` entry, set by hand for now, maps the collection's documents to a uid for [erasure](erasure.md#erasing-a-user-the-personal-data-map). |
| `share` | Reserved for federation between projects (section 8, item 7). Nothing yet. |

## The CLI

```sh
# print the generated values
flyerbase contract render contracts/

# merge them after the release's own values
helm upgrade demo-dev deploy/charts/flyerbase-env -f values.yaml \
  -f <(flyerbase contract render contracts/)

# in CI: compile, and fail if a committed copy is stale
flyerbase contract check -generated deploy/contracts.values.yaml contracts/
```

Directories are walked. Files of other kinds, Helm templates and
`node_modules` are skipped. Compilation fails when two contracts claim one
collection or one rules file name, when a schema or rules file is missing, and
when an index or search field is not in the schema.

Helm merges maps and replaces lists. `data.types` and `rules.files` from the
contracts merge with the release's own, but `vectors.specs` from the contracts
replaces the release's list, so declare every vector index in a contract or
none.

## Why a compiler and not a controller

Decision A5 asked for a dedicated controller or a Crossplane composition. Every
resource a contract generates is chart values today, not a Kubernetes object,
so a controller would have nothing in the cluster to own, and Crossplane would
add an operator for a pure transform. A compiler that CI and the CLI run keeps
the generated layer reviewable in pull requests. Reopen this when the small
resources become custom resources.
