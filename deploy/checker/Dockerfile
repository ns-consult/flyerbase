# The checker image (issue #345; docs/problems.md, "The platform's checker"):
# flyerbase-checker, which finds hand-ins and records their verdicts, and
# flyerbase-check-exec, the check executor that each sandbox pod runs, with
# the Go toolchain and git that checks need. Build from the repo root:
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
RUN go build -trimpath -o /out/ ./cmd/flyerbase-checker ./cmd/flyerbase-check-exec

FROM golang:1.27
# The modules checks build with, readable by everyone and written by no one.
COPY --from=build /go/pkg/mod /go/pkg/mod
COPY --from=build /out/flyerbase-checker /out/flyerbase-check-exec /usr/local/bin/
RUN useradd --uid 65532 --user-group --no-create-home --home-dir /work checker && \
    mkdir /work && chown checker:checker /work
# Checks never download, and use the Go they find. HOME and the build
# cache go on the writable volume.
ENV GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local HOME=/work GOCACHE=/work/.cache/go-build
USER 65532:65532
WORKDIR /work
EXPOSE 8888
ENTRYPOINT ["/usr/local/bin/flyerbase-check-exec", "-dir", "/work"]
