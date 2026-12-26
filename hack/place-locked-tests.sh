#!/usr/bin/env bash
# Puts the locked tests of the tasks in problems/ in their places, and names
# their packages for the linter. A hand-in brings its task's tests along and may
# not change them (docs/problems.md#the-locked-tests-come-along), so one that the
# linter refuses would leave every pull request for its task red.
#
# A test that the branch has already stays as it is there, unless the task says
# that its own takes the place of just that one. A task that brings nothing else
# is done, and left alone. So is one whose tests don't compile without the
# task's fix: the linter can't read those yet. This changes the checkout, so it
# wants a clean one. After it on your own machine, git reset --hard takes the
# tests away again.
set -euo pipefail
cd "$(dirname "$0")/.."

if [ -n "$(git status --porcelain)" ]; then
  echo "This changes the checkout it runs in, so commit or remove what is in it first." >&2
  exit 1
fi
bin=$(mktemp -d)
trap 'rm -rf "$bin"' EXIT
go build -o "$bin/flyerbase" ./cmd/flyerbase

packages=()
for spec in problems/*/*/task.yaml; do
  "$bin/flyerbase" problems add-tests -spec "$spec" > /dev/null
  replaced=()
  mapfile -t there < <(git diff --name-only)
  for f in "${there[@]}"; do
    if grep -qE "replaces: *[\"']?$(git show ":$f" | sha256sum | cut -d' ' -f1)" "$spec"; then
      replaced+=("$f")
    else
      git checkout --quiet -- "$f"
    fi
  done
  mapfile -t new < <(git ls-files --others --exclude-standard)
  new+=("${replaced[@]}")
  if [ ${#new[@]} -eq 0 ]; then
    echo "$spec: the branch has its locked tests already"
    continue
  fi
  mapfile -t dirs < <(printf '%s\n' "${new[@]}" | grep '\.go$' | grep -v '\(^\|/\)testdata/' | xargs -r -n1 dirname | sed 's|^|./|' | sort -u)
  if [ ${#dirs[@]} -gt 0 ] && ! go test -vet=off -run '^$' "${dirs[@]}" > "$bin/out" 2>&1; then
    cat "$bin/out"
    echo "::warning title=Locked tests::The locked tests of $spec don't compile yet, so the linter hasn't read them."
    git clean --quiet --force -- "${new[@]}"
    [ ${#replaced[@]} -eq 0 ] || git checkout --quiet -- "${replaced[@]}"
    continue
  fi
  git add -- "${new[@]}"
  packages+=("${dirs[@]}")
  printf '%s: %s\n' "$spec" "${new[*]}"
done
printf 'packages=%s\n' "$(printf '%s\n' "${packages[@]}" | sort -u | paste -sd' ')" | tee -a "${GITHUB_OUTPUT:-/dev/null}"
