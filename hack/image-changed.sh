#!/usr/bin/env bash
# Says whether a service's image has to be built again: "same" when nothing
# that goes into it changed since the commit its pinned digest was built from
# (or :main, if nothing pins it), and "changed" otherwise. images.yml skips the
# images that are the same, so that a push to main restarts only the pods it
# changes.
#
#   hack/image-changed.sh <image> <files> <commands> [<more paths>...]
#
# <image> is the repository of the image, without a tag, <files> the files
# that pin its digest (spaces between them), and <commands> the Go
# commands it holds: names under cmd/, or paths. It may be empty.
# Anything it can't find out counts as a change.
#
# LATER in the environment names folders whose changes can wait for a day, with
# spaces between them: code that is linked in but that the commands take only
# types from. They come along with the next change that counts.
set -uo pipefail

image=$1 files=$2 commands=$3
shift 3
name=${image##*/}
changed() { echo "$name: $1" >&2; echo changed; exit 0; }

# The digest every file pins on the latest main, on the line itself (values)
# or two lines below the name (kustomization). An earlier run may have moved
# it since the commit that is checked out here.
git fetch --quiet --depth=1 origin main || changed "can't fetch main"
main=$(git rev-parse FETCH_HEAD)
digests=$(for f in $files; do
  git show "$main:$f" 2>/dev/null |
    sed -nE "s/^    ${name}: \"?(sha256:[0-9a-f]{64})\"?.*/\1/p; /^  - name: ${name}\$/{n;n;s/^    digest: (sha256:[0-9a-f]{64}).*/\1/p;}" |
    grep . || echo none
done | sort -u)
# No file has a place for a digest of this image: whoever runs it takes :main.
if [ "$digests" = none ] && ! for f in $files; do git show "$main:$f" 2>/dev/null; done |
  grep -E "^    ${name}: |^  - name: ${name}\$" >/dev/null; then
  digests=$(gcloud artifacts docker images describe "$image:main" --format='value(image_summary.digest)')
fi
[[ $digests =~ ^sha256:[0-9a-f]{64}$ ]] || changed "no single pinned digest"

# Each image is tagged with the commit it was built from.
built=$(gcloud artifacts docker tags list "$image" --filter="version~$digests" --format='value(tag.basename())' | grep -E '^[0-9a-f]{40}$' | head -1)
[ -n "$built" ] || changed "can't tell which commit $digests was built from"
git cat-file -e "$built^{commit}" 2>/dev/null || git fetch --quiet --depth=1 origin "$built" || changed "can't fetch $built"

# An old image is built again for the fixes in what it is based on.
age=$((($(date +%s) - $(git show -s --format=%ct "$built")) / 86400))
[ "$age" -lt 7 ] || changed "built $age days ago"

waits=()
[ "$age" -ge 1 ] || for d in ${LATER:-}; do waits+=(":(exclude)$d"); done

root=$(git rev-parse --show-toplevel)
targets=()
for c in $commands; do
  case $c in */*) targets+=("./$c") ;; *) targets+=("./cmd/$c") ;; esac
done
paths=("$@")
if [ ${#targets[@]} -gt 0 ]; then
  dirs=$(go list -deps -f '{{if .Module}}{{if .Module.Main}}{{.Dir}}{{end}}{{end}}' "${targets[@]}") && [ -n "$dirs" ] || changed "can't list its packages"
  paths+=(go.mod go.sum)
  while read -r d; do paths+=("${d#"$root"/}"); done <<<"$dirs"
fi
[ ${#paths[@]} -gt 0 ] || changed "it names nothing to compare"
diff=$(git diff --name-only "$built" HEAD -- "${paths[@]}" ':(exclude)*_test.go' "${waits[@]}") || changed "can't compare with $built"
[ -z "$diff" ] || changed "since $built: $(echo "$diff" | head -5 | tr '\n' ' ')"
echo "$name: nothing changed since $built" >&2
echo same
