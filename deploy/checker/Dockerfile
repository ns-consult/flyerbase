# The checker image (issue #345; docs/problems.md, "The platform's checker"):
# flyerbase-checker, which finds hand-ins and records their verdicts,
# flyerbase-check-exec, the check executor that each sandbox pod runs, with
# the Go toolchain, Node and git that checks need, and flyerbase-lock-assistant,
# which attacks specs and tries its fakes in the same pods (issue #344).
# Build from the repo root:
#   docker build -f deploy/checker/Dockerfile -t flyerbase-checker .
# Checks run with GOPROXY=off, so the module cache holds this repository's
# modules. A base whose go.mod moves ahead of the image can't load, and its
# hand-ins wait for the next image (the checker retries them).
# Executor pods run under gVisor with no network, no service account token
# and a read-only root: /work, a volume, is their only writable place, and
# holds each check and the build cache (hack/checker-image-smoke.sh).
FROM golang:1.27 AS modules
WORKDIR /src
COPY go.mod go.sum ./
# Without what no check reads: the modules' archives, half of the download,
# since go builds from them unpacked; and a test fixture in a dependency, a
# program built with Go 1.17, which the image scan rightly calls full of
# holes.
RUN go mod download && \
    chmod -R u+w /go/pkg/mod/github.com/in-toto && \
    find /go/pkg/mod/github.com/in-toto -path '*/test/data/helloworld' -delete && \
    find /go/pkg/mod/cache/download -name '*.zip' -delete

FROM modules AS build
COPY . .
ENV CGO_ENABLED=0 GOOS=linux
RUN --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -o /out/ ./cmd/flyerbase-checker ./cmd/flyerbase-check-exec ./cmd/flyerbase-lock-assistant
# For the next stage: a test that imports every package from outside this
# repository that its own packages and tests build with.
RUN mkdir -p /warm/warm && cp go.mod go.sum /warm && \
    go list -deps -test -f '{{if and (ne .Name "main") (not (and .Module .Module.Main))}}{{.ImportPath}}{{end}}' ./... > /tmp/deps && \
    { echo 'package warm'; echo 'import ('; \
      grep -vE '^$| |(^|/)internal(/|$)|^vendor/' /tmp/deps | sort -u | sed 's/.*/\t_ "&"/'; \
      echo ')'; } > /warm/warm/warm_test.go

# Those packages compiled and vetted, as go test does it in the image below,
# so that a check only has the repository's own packages left: seconds
# instead of minutes. The stage changes only when they do.
FROM golang:1.27-alpine AS cache
ENV CGO_ENABLED=0 GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local GOCACHE=/cache
COPY --from=build /warm /warm
WORKDIR /warm
RUN --mount=type=bind,from=modules,source=/go/pkg/mod,target=/go/pkg/mod \
    go test -exec true ./warm

# The packages of each TypeScript package whose tests a check can run, as its lock file
# has them (docs/problems.md, "Tests in TypeScript"). No package's script runs. Each is found
# by its lock file's hash, so a base whose lock file moves ahead of the image waits for
# the next one, as with go.mod.
FROM node:22-alpine AS node
WORKDIR /src
COPY sdk/web/package.json sdk/web/package-lock.json sdk/web/
COPY migrate/firebase-bridge/package.json migrate/firebase-bridge/package-lock.json migrate/firebase-bridge/
RUN for p in sdk/web migrate/firebase-bridge; do \
      (cd "$p" && npm ci --ignore-scripts --no-audit --no-fund) && \
      to="/packages/$(sha256sum "$p/package-lock.json" | cut -d' ' -f1)" && \
      mkdir -p "$to" && mv "$p/node_modules" "$to/" || exit 1; \
    done

# Alpine: the Debian image also carries curl, perl, python and ssh, which
# checks don't use and whose holes would block the image. It has no C
# compiler, so checks build with cgo off, like the services.
FROM golang:1.27-alpine
# images.yml passes the date, so that it installs git anew each day rather
# than take the layer with an older one from its cache. tini is process 1.
ARG DAY
RUN apk add --no-cache git tini libstdc++ && \
    addgroup -g 65532 checker && adduser -D -H -u 65532 -G checker -h /work checker && \
    mkdir -p /work && chown checker:checker /work
WORKDIR /work
# The modules checks build with, readable by everyone and written by no one,
# and the build cache that each check's own starts off with. With --link they
# stay the same layers, 1 GB, when the ones before them change.
COPY --link --from=modules /go/pkg/mod /go/pkg/mod
COPY --link --from=cache /cache /opt/go-build
COPY --link --from=node /usr/local/bin/node /usr/local/bin/
COPY --link --from=node /packages /opt/node-packages
COPY --link --from=build /out/flyerbase-checker /out/flyerbase-check-exec /out/flyerbase-lock-assistant /usr/local/bin/
# Checks never download, and use the Go they find. HOME and the build
# cache go on the writable volume.
ENV GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local HOME=/work GOCACHE=/work/.cache/go-build \
    FLYERBASE_NODE_MODULES=/opt/node-packages
USER 65532:65532
EXPOSE 8888
# A program that a test leaves behind becomes a child of process 1. tini has it
# go once it has ended, so that a test can wait for that, as anywhere else.
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/flyerbase-check-exec", "-dir", "/work", "-warm-cache", "/opt/go-build"]
