# Spike: Cedar rules bake-off

Issue: #7. Validates decision 1 in [the spec](../../docs/architecture/spec.md#16-decisions)
(Cedar plus OpenFGA).

## Verdict

**Keep Cedar.** All ten representative rules are expressible, validate against a
schema, and pass 36 allow and deny cases. Nothing needed contortions; three rules
need the enforcement point (PEP) to prepare data before calling the rules engine,
which is the design the spec already assumes. Partial evaluation works well enough
for rules-as-filters but is experimental upstream, so the plan endpoint should stay
behind a feature flag and keep Firebase's reject-the-query fallback.

The reopen condition was "cross-document rules or query filters cannot be expressed
without contortions". Neither happened.

## Run it

```sh
python -m venv .venv && .venv/bin/pip install -r spikes/cedar-rules/requirements.txt
.venv/bin/python spikes/cedar-rules/run.py      # add -v to print the rule 8 residual
```

`run.py` validates `policies/*.cedar` against `schema.cedarschema`, runs every case
in `cases.json` against `fixtures.json`, then runs the partial evaluation check.
cedarpy 4.12.2 wraps the Rust `cedar-policy` crate.

## The ten rules

| # | Rule | File | How it maps |
|---|---|---|---|
| 1 | Owner-only | `01-owner-only.cedar` | `resource.owner == principal`. For create, the PEP passes the proposed document as the resource. |
| 2 | Role claim | `02-role-claim.cedar` | Token claims become `principal.roles`. Admin and moderator. |
| 3 | Shared-with | `03-shared-with.cedar` | `resource.readers.contains(principal)` |
| 4 | Cross-document lookup | `04-cross-document.cedar` | Task holds an entity reference to its Project; `resource.project.editors.contains(principal)`. PEP loads the Project. |
| 5 | Field-level write limits | `05-field-limits.cedar` | Data API computes `context.updateMask`; a `forbid ... unless` allow-list of fields. Binds admins too. |
| 6 | Public read | `06-public-read.cedar` | Unscoped principal, so `Guest` (no token) matches. |
| 7 | Storage path rule | `07-storage-path.cedar` | Folder hierarchy from the path, `{owner}` wildcard bound to an attribute, `size` and `contentType like "image/*"`. |
| 8 | Query constraint | `08-query-constraint.cedar` | Page cap as a `forbid`; `published` as a residual from partial evaluation. |
| 9 | App-attested action | `09-app-attested.cedar` | Verified app token in `context.app`; `forbid` create of orders without it. |
| 10 | Time-boxed access | `10-time-boxed.cedar` | `datetime` attribute compared with `context.now`, set by the engine. |

## Findings

1. **Cedar wants typed collections.** Firestore documents are schemaless; Cedar
   validation needs an entity type per collection with typed attributes. That is a
   feature (rules that name a field that cannot exist fail at deploy time) but it
   means a Flyerbase `RuleSet` must carry a schema for every collection its rules
   mention. Untyped collections can only be governed by scope, not by field values.
2. **No `get()`, so the PEP prepares entities.** Cross-document rules work through
   entity references (`resource.project.editors`) and the PEP must load the
   referenced documents from the projection at a known sequence. The rules engine
   should derive the load list from the schema and the policies, not ask each API
   to guess. Relationship-heavy cases (teams, folders, nested sharing) are better
   answered by OpenFGA and injected as entity parents, as the spec proposes.
3. **No string interpolation.** Firebase writes `/users/{uid}` and compares `uid` to
   `request.auth.uid`. Cedar cannot build or compare against entity id strings, so
   the `RuleSet` should declare path templates and the Storage API binds wildcards
   to typed attributes (`owner: User`). This is a small DSL on our side.
4. **Update semantics are the PEP's job.** Firebase's `request.resource.data` and
   `diff().affectedKeys()` become: proposed document as resource on create, current
   document plus `updateMask` on update. Value checks on the *new* data of an update
   (e.g. "title under 100 chars") need the proposed values in context; that needs a
   typed `proposed` record per collection in the schema. Not done in this spike.
5. **`forbid` is the right tool for invariants.** Field limits, page caps and app
   attestation are all `forbid ... unless`, which cannot be bypassed by a later
   `permit`. This reads better than the Firebase equivalent.
6. **Partial evaluation works, with caveats.**
   - With the resource unknown, a guest `list` on posts leaves exactly one residual,
     `resource is Post && resource.published`, which translates to a `WHERE`.
     An admin gets `resource is Post` (everything); an owner gets an `owner == alice`
     residual alongside `published`, i.e. an `OR` filter.
   - The schema must be passed in, or the action is treated as unknown.
   - Residuals are not fully simplified (`true && (x && false)` survives). The plan
     endpoint needs a constant-folding pass before translating to SQL.
   - Upstream marks `partial-eval` experimental and outside semver. The Rust crate
     also has a newer type-aware partial evaluator (TPE) aimed at exactly this use;
     cedarpy does not expose it. The Go service in #14 should evaluate both.
7. **Language bindings.** The reference implementation is Rust. For the rules
   engine (#14) the options are a Rust service, Go via `cedar-go` (check its
   partial-evaluation support), or Go calling Rust. To settle in #14.

## Follow-ups

- #14 rules engine: entity loading from schema, plan endpoint with simplification.
- #4 CI: run `run.py` on every PR.
- Typed `proposed` record for value checks on updates.
- Path template DSL for storage rules.
