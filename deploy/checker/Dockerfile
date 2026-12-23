# The checker image (issue #345; docs/problems.md, "The platform's checker"):
# flyerbase-checker, which finds hand-ins and records their verdicts,
# flyerbase-check-exec, the check executor that each sandbox pod runs, with
# the Go toolchain and git that checks need, and flyerbase-lock-assistant,
# which attacks specs and tries its fakes in the same pods (issue #344).
# Build from the repo root:
#   docker build -f deploy/checker/Dockerfile -t flyerbase-checker .
# Checks run with GOPROXY=off, so the module cache holds this repository's
# modules. A base whose go.mod moves ahead of the image can't load, and its
# hand-ins wait for the next image (the checker retries them).
# Executor pods run under gVisor with no network, no service account token
# and a read-only root: /work, a volume, is their only writable place, and
# holds each check and the build cache (hack/checker-image-smoke.sh).
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ENV CGO_ENABLED=0 GOOS=linux
RUN go build -trimpath -o /out/ ./cmd/flyerbase-checker ./cmd/flyerbase-check-exec ./cmd/flyerbase-lock-assistant
# A test fixture in a dependency: a program built with Go 1.17, which the
# image scan rightly calls full of holes. No check runs it.
RUN chmod -R u+w /go/pkg/mod/github.com/in-toto && \
    find /go/pkg/mod/github.com/in-toto -path '*/test/data/helloworld' -delete

# Alpine: the Debian image also carries curl, perl, python and ssh, which
# checks don't use and whose holes would block the image. It has no C
# compiler, so checks build with cgo off, like the services.
FROM golang:1.27-alpine
RUN apk add --no-cache git
# The modules checks build with, readable by everyone and written by no one.
COPY --from=build /go/pkg/mod /go/pkg/mod
COPY --from=build /out/flyerbase-checker /out/flyerbase-check-exec /out/flyerbase-lock-assistant /usr/local/bin/
RUN addgroup -g 65532 checker && adduser -D -H -u 65532 -G checker -h /work checker && \
    mkdir -p /work && chown checker:checker /work
# Checks never download, and use the Go they find. HOME and the build
# cache go on the writable volume.
ENV GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local HOME=/work GOCACHE=/work/.cache/go-build
USER 65532:65532
WORKDIR /work
EXPOSE 8888
ENTRYPOINT ["/usr/local/bin/flyerbase-check-exec", "-dir", "/work"]
