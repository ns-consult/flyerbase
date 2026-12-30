# What stays compatible

Flyerbase is pre-alpha, and its releases are numbered `0.MINOR.PATCH`:

- A **patch** release (0.1.0 to 0.1.1) has fixes. It breaks nothing in the table below
  and needs no step by hand.
- A **minor** release (0.1 to 0.2) may break something. The
  [changelog](../CHANGELOG.md) then says so under **Breaking**, with what to do.

Upgrade one minor release at a time: that is what is tested. Read the changelog's
**Steps by hand** first.

| What | Between minor releases | What checks it |
| --- | --- | --- |
| Event types (`document.v1.updated` and so on) | Stay compatible within `v1`: only new optional fields. The log keeps old events, so every release reads them. | Each pull request is compared with the base branch, and stored events of every kind are read again ([events.md](events.md#evolving-a-schema)). |
| Commit log, archive and stored files | A newer release reads what an older one wrote, and an upgrade changes nothing by hand. | The upgrade test. It covers a Data API write, an account and a stored file, not the archive's files. |
| Projections in Postgres | Their tables may change. They are built from the log, so nothing is lost, and the service does it itself. Don't read the tables from your own programs. | The upgrade test. |
| Firestore endpoint | Follows Firestore. A change that brings it closer to Firestore isn't called breaking, but the changelog names it. | Firebase's own SDKs and their tests ([firestore-api.md](firestore-api.md#compatibility)). |
| HTTP APIs under `/v1` | Meant to stay compatible: new fields and new routes only. Ignore fields that you don't know. | The Data API's answers in tests are held against its [description](schemas/openapi/data-api.openapi.json). Nothing yet compares it with the last release's, and the other services have no description. |
| Resources of `flyerbase.dev/v1alpha1` | May change. | Nothing yet. |
| Chart values, `flyerbase` commands and flags, web and Go SDK | May change. | Nothing yet. |

What is on `main` between two releases, everything under `internal/`, and the console's
own API have no promise at all.

## When something goes away

It is marked as deprecated in the changelog and in its page first, and stays for at
least one minor release after that. A security fix may be quicker. The changelog says
so then.

## Going back

`helm rollback` to the release before works when an upgrade failed and its pods never
served ([operations.md](operations.md#a-failed-upgrade)). Going back after the new
release has written data isn't tested. Restore a backup instead.

## Which releases get fixes

The latest one. A fix comes as a patch release of it, so that you can take it without
the rest of `main`. [SECURITY.md](../SECURITY.md#supported-versions) says how a security
fix is announced.
