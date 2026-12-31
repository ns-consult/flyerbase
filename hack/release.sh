#!/usr/bin/env bash
# Builds what a release publishes (docs/releasing.md). It writes nothing outside
# its output directory, and pushes images only when it is told to.
#
#   hack/release.sh files v0.1.0 out/    the chart, the controllers' manifests and the CLI
#   hack/release.sh images v0.1.0 out/   an image index of each service, amd64 and arm64
#
# IMAGES is the repository that the images go to and that the chart names. PUSH=1
# pushes them, and writes their digests to out/images.json. "images" needs docker
# with buildx, "files" kubectl and helm.
set -euo pipefail

what=${1:?files or images} version=${2:?a version, v0.1.0} out=${3:?an output directory}
IMAGES=${IMAGES:-ghcr.io/ns-consult/flyerbase}
ROOT=$(cd "$(dirname "$0")/.." && pwd)

# Every service that the chart or a controller's manifest runs. Not here: the
# checker (deploy/checker), over 1 GB, which only the problems desk uses.
services=(auth config console data desk dispatcher environments firestore functions hibernate
  hosting messaging modelgw realtime rollouts rules sandbox storage tools)

[[ $version =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$ ]] ||
  { echo "$version is not a version such as v0.1.0 or v0.2.0-rc.1" >&2; exit 1; }
mkdir -p "$out"
out=$(cd "$out" && pwd)

# A copy of the commit, so that the chart that the CLI carries names this
# release's images too, and the checkout stays as it is.
src=$(mktemp -d)
trap 'rm -rf "$src"' EXIT
git -C "$ROOT" archive HEAD | tar -x -C "$src"
charts=("$src/deploy/charts/flyerbase-env" "$src/deploy/charts/flyerbase-identity")

# replace sets the one line of a file that matches.
replace() {
  [ "$(grep -cE "$2" "$1")" = 1 ] || { echo "$1 should have one line like $2" >&2; exit 1; }
  sed -i -E "s|$2|$3|" "$1"
}
for chart in "${charts[@]}"; do
  replace "$chart/values.yaml" '^  repository: us-east1-docker\.pkg\.dev/.*$' "  repository: $IMAGES"
  replace "$chart/values.yaml" '^  tag: main$' "  tag: $version"
  replace "$chart/Chart.yaml" '^version: .*$' "version: ${version#v}"
  replace "$chart/Chart.yaml" '^appVersion: .*$' "appVersion: \"$version\""
done

# build OS ARCH DIRECTORY PROGRAM...
build() {
  mkdir -p "$3"
  (cd "$src" && CGO_ENABLED=0 GOOS=$1 GOARCH=$2 go build -trimpath -buildvcs=false \
    -ldflags "-s -w -X github.com/ns-consult/flyerbase/internal/version.Version=$version" -o "$3/" "${@:4}")
}

files() {
  local chart
  for chart in "${charts[@]}"; do helm package "$chart" -d "$out" >/dev/null; done
  # The controllers of a cluster, with this release's images.
  local c
  for c in environments functions; do
    replace "$src/deploy/$c/kustomization.yaml" '^    newName: .*$' "    newName: $IMAGES/flyerbase-$c"
    replace "$src/deploy/$c/kustomization.yaml" '^    digest: .*$' "    newTag: $version"
    kubectl kustomize "$src/deploy/$c" > "$out/flyerbase-$c.yaml"
    grep -q "image: $IMAGES/flyerbase-$c:$version$" "$out/flyerbase-$c.yaml"
  done
  cp "$src/deploy/environments/nats-values.yaml" "$out/nats-values.yaml"
  local os arch name
  for os in linux darwin; do
    for arch in amd64 arm64; do
      name=flyerbase-${version#v}-$os-$arch
      build "$os" "$arch" "$src/cli/$name" ./cmd/flyerbase ./cmd/flyerbase-emulator
      cp "$src/LICENSE" "$src/cli/$name/"
      tar -C "$src/cli" -czf "$out/$name.tar.gz" "$name"
    done
  done
  (cd "$out" && sha256sum -- *.tgz *.tar.gz *.yaml > SHA256SUMS && cat SHA256SUMS)
}

images() {
  # A service that the chart runs and that has no image here would only be
  # noticed by whoever turns it on.
  local used s
  used=$(grep -rhoE '"name" "flyerbase-[a-z-]+"' "${charts[@]/%//templates}" | grep -oE 'flyerbase-[a-z-]+' | sort -u)
  for s in $used; do
    # The last two run in the checker's image. The sandbox runtime has no
    # directory of its name in cmd, and is built below.
    case $s in flyerbase-checker | flyerbase-check-exec | flyerbase-lock-assistant) continue ;; esac
    if [ -d "$src/cmd/$s" ] && [[ " ${services[*]/#/flyerbase-} " != *" $s "* ]]; then
      echo "the chart runs $s, which isn't in the release" >&2
      exit 1
    fi
  done
  local arch
  for arch in amd64 arm64; do build linux "$arch" "$src/bin/$arch" "${services[@]/#/./cmd/flyerbase-}"; done
  : > "$out/images.txt"
  for s in "${services[@]}"; do
    index "flyerbase-$s" --build-arg "CMD=flyerbase-$s" --build-arg "VERSION=$version" \
      -f "$src/deploy/Dockerfile.release" "$src/bin"
  done
  index flyerbase-sandbox-runtime -f "$src/deploy/sandbox/Dockerfile" "$src"
  jq -R -s -c '[split("\n")[] | select(. != "") | split(" ") | {name: .[0], digest: .[1]}]' "$out/images.txt" > "$out/images.json"
}

# index builds one image for both architectures: index NAME BUILDX-ARGUMENTS...
index() {
  local meta=$src/meta.json to=(--output type=cacheonly)
  if [ "${PUSH:-}" = 1 ]; then to=(--push); fi
  docker buildx build --quiet --platform linux/amd64,linux/arm64 -t "$IMAGES/$1:$version" \
    --metadata-file "$meta" "${to[@]}" "${@:2}" >/dev/null
  echo "built $1"
  if [ "${PUSH:-}" = 1 ]; then echo "$1 $(jq -er '."containerimage.digest"' "$meta")" >> "$out/images.txt"; fi
}

case $what in
  files | images) "$what" ;;
  *) echo "files or images, not $what" >&2; exit 1 ;;
esac
