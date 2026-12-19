# Contributing to Flyerbase

Thanks for helping. Flyerbase is early, so the most useful contributions right now
are small, focused pull requests against an open issue.

## How work is organised

- Each phase in the [roadmap](README.md#roadmap) has an epic issue with small
  sub-issues. Pick one, say you are on it, and keep the PR to that issue.
- Design lives in [`docs/architecture/`](docs/architecture/). Decisions are recorded
  as ADRs in [`docs/adr/`](docs/adr/README.md). A change that contradicts a decision needs a
  new ADR that supersedes it.
- Phase 0 experiments go under `spikes/<name>/` with a README that states the
  verdict.

## Development setup

You need Go (the version is pinned by the `toolchain` line in [`go.mod`](go.mod);
with `GOTOOLCHAIN=auto`, the default, any Go 1.21 or newer downloads it for you),
Docker, and `make`.

```sh
make build test lint     # what CI runs for Go
make dev-up              # local kind cluster with the platform installed
```

See [`docs/dev.md`](docs/dev.md) for the local cluster.

## Pull requests

- One issue per PR, with `Closes #N` in the description.
- CI ([`.github/workflows/ci.yml`](.github/workflows/ci.yml)) must pass: Go build,
  test and lint, Markdown lint and link check, Cedar policy validation.
- Keep commits readable; we squash on merge.
- New Go code gets tests. New Cedar rules get allow and deny cases.

## Licence

Flyerbase is licensed under the [Apache License 2.0](LICENSE). By contributing you
agree that your contributions are licensed under the same terms. Add a
`Signed-off-by` line to your commits (`git commit -s`) to certify the
[Developer Certificate of Origin](https://developercertificate.org/).

## Conduct and security

Everyone taking part follows the [code of conduct](CODE_OF_CONDUCT.md). Report
security problems privately as described in [SECURITY.md](SECURITY.md), not in a
public issue.
