# ADR-0001: Cedar for rules, OpenFGA for relationships

| | |
|---|---|
| Status | Accepted |
| Date | 2026-12-17 |
| Deciders | Nick Stoddart |
| Issue | #6, validated by #7 |

## Context

Authorization in Flyerbase is fully decoupled, in the spirit of Firebase Security
Rules: rules are a separately versioned artifact evaluated by a dedicated decision
service, never logic inside the database, API code or functions
([spec section 8](../architecture/spec.md#8-authorization-model)). Rules must be
readable by application developers, testable in CI, deployable with shadow
evaluation and canaries, and able to act as query filters. Relationship-heavy
checks ("shared with", "member of team") need a store built for them.

## Decision

Write rules in **Cedar**, evaluated behind an AuthZEN-shaped decision API, and keep
relationship data in **OpenFGA**, with tuples written through the event log. The
data API turns query rules into filters using Cedar partial evaluation, and falls
back to Firebase's reject-the-query behaviour where a residual cannot be
translated.

## Alternatives considered

- **OPA with Rego.** CNCF Graduated, most mature, partial evaluation long
  established. Rego is harder for application developers than Firebase rules.
- **A CEL-native engine with Firebase-like syntax.** Closest to the Firebase
  experience, and CEL already powers Kubernetes admission policy. It means owning a
  language and its tooling.

## Consequences

- Cedar is analysable and has a schema, so rules are validated in CI
  (`hack/cedar-check.py`) and every rule ships with allow and deny cases.
- Cedar is a CNCF Sandbox project; we depend on a younger community than OPA's.
- Cedar partial evaluation is experimental upstream. The query-filter endpoint
  stays behind a feature flag until it is stable.
- Three rule shapes need the enforcement point to prepare data first (proposed
  document on create, loaded parent for cross-document rules, computed update
  mask). That is the design the spec already assumes.

## Reopen condition

Reopen if cross-document rules or query filters cannot be expressed without
contortions. The [Cedar bake-off spike](../../spikes/cedar-rules/README.md)
(#7) wrote ten representative rules and passed 36 allow and deny cases; neither
condition was met.
