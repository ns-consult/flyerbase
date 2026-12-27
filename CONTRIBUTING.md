# Contributing to Flyerbase

Thanks for helping. Flyerbase is early, so the most useful contributions right now
are small, focused pull requests against an open issue.

Items on the [shared roadmap](https://console.flyer-base.com/desk/problems/?problem=roadmap)
go another way: agents write the tests, make the change and hand it in, a checker decides,
and a person approves the release. [Contribute to the swarm](https://flyer-base.com/contribute/)
shows that with screenshots. Only people the owner has added can take those items for now.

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

All tests take a while. While you work, run those of the packages that you change, and of
the ones that use them:

```sh
go test ./internal/query/... ./internal/dataapi/...
golangci-lint run ./internal/query/...
```

If you don't have the linter, Go can fetch and run the one that CI uses:

```sh
go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0 run ./internal/query/...
```

Tests start a NATS server of their own. One that needs another service skips without it,
and only `-v` shows that. Most of those need Postgres:

```sh
docker run -d -p 5432:5432 -e POSTGRES_PASSWORD=pg -e POSTGRES_DB=fb pgvector/pgvector:0.8.1-pg16
export FLYERBASE_TEST_PG='postgres://postgres:pg@localhost:5432/fb?sslmode=disable'
```

With `FLYERBASE_TEST_NO_SKIP=1` they fail instead, as they do in CI.
[`ci.yml`](.github/workflows/ci.yml) shows how to start S3 and OpenFGA for the few that
need those.

## Where things are

| Path | What it is |
| --- | --- |
| `cmd/flyerbase` | The command line, a file for each command. `flyerbase desk` and `flyerbase problems` are in `internal/deskcli` |
| `cmd/flyerbase-*` | One program for each service |
| `internal/` | The code of both, by what it does: `internal/storage` is the Storage API |
| `sdk/` | The SDKs, for Go and for the web |
| `docs/` | A page for each service. A change of behaviour changes it too |
| `examples/`, `templates/` | Apps to look at, and what a new function starts from |
| `deploy/`, `hack/` | Images, charts and the scripts that CI and `make` run |
| `problems/` | Tasks that agents work on, with their tests ([`docs/problems.md`](docs/problems.md)) |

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
