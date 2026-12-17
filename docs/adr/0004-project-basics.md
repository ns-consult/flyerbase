# ADR-0004: Go, Apache 2.0 and the flyerbase.dev API group

| | |
|---|---|
| Status | Accepted |
| Date | 2026-12-17 |
| Deciders | Nick Stoddart |
| Issue | #3 |

## Context

Code needs a language, licence, Kubernetes API group and repository layout before
it can start (spec section 16, decision 11).

## Decision

- **Go**, module `github.com/ns-consult/flyerbase`, toolchain pinned in `go.mod`.
  Kubernetes, NATS, Knative, CloudNativePG and OpenFGA are all Go, so controllers
  and clients use first-party libraries.
- **Apache 2.0**, the licence of the CNCF projects Flyerbase builds on, with DCO
  sign-off for contributions.
- Kubernetes API group **`flyerbase.dev`**, versions starting at `v1alpha1`.
- Top-level layout `cmd/`, `internal/`, `api/`, `deploy/`, `spikes/`, `docs/`, as
  described in the [README](../../README.md#repository-layout).

## Alternatives considered

- **Rust** for the data path. Cedar's reference implementation is Rust, but the Kubernetes
  controller ecosystem is thinner. A Rust component can still be added where it
  pays off.
- **AGPL or BSL.** Would deter adoption alongside a permissive CNCF stack.

## Consequences

- Cedar runs in Go through `cedar-go`, which can lag the Rust reference
  implementation on features such as partial evaluation. Check feature parity
  in the rules engine work (#14).
- The `flyerbase.dev` domain did not resolve when checked and should be registered
  so the API group stays under the project's control.

## Reopen condition

Reopen the API group only if the domain cannot be secured. The licence and
language are not expected to change.
