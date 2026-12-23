# Fixed red team findings

Each JSON file here is a finding from `flyerbase-redteam run` that has been
fixed on main: the steps that once breached a fresh install. Add a finding
here in the same change as its fix, never before (see docs/redteam.md).

`go run ./cmd/flyerbase-redteam replay test/redteam` replays every one on a
fresh install and fails if any still breaches.
