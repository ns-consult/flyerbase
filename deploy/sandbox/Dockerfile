# The sandbox runtime image (ADR-0012): the executor plus the interpreters
# that agent-written programs run on. Build from the repo root:
#   docker build -f deploy/sandbox/Dockerfile -t flyerbase-sandbox-runtime .
# Pods from this image run under gVisor with no network, no service account
# token and a read-only root; /work is a tmpfs (see the SandboxTemplate).
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ENV CGO_ENABLED=0 GOOS=linux
RUN GOARCH=$TARGETARCH go build -trimpath -o /out/flyerbase-sandbox-exec ./cmd/flyerbase-sandbox-exec

FROM python:3.14-slim-trixie
# Node.js for javascript programs; nothing else is installed, and pip is
# removed so programs cannot install packages even if egress were open.
RUN apt-get update && \
    apt-get install -y --no-install-recommends nodejs && \
    rm -rf /var/lib/apt/lists/* && \
    pip uninstall -y pip setuptools wheel 2>/dev/null || true && \
    useradd --uid 65532 --user-group --no-create-home --home-dir /work sandbox && \
    mkdir /work && chown sandbox:sandbox /work
COPY --from=build /out/flyerbase-sandbox-exec /usr/local/bin/flyerbase-sandbox-exec
USER 65532:65532
WORKDIR /work
EXPOSE 8888
ENTRYPOINT ["/usr/local/bin/flyerbase-sandbox-exec", "-dir", "/work"]
