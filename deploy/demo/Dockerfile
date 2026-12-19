# The hosted demo's image (deploy/demo): both agent programs, the demo's
# web host, and the agents' manifests and prompts. Build from the repo root:
#   docker build -f deploy/demo/Dockerfile .
# There is no entrypoint: each agent's Function names its program as the
# first arg, and the host's Knative Service runs /flyer-demo.
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ENV CGO_ENABLED=0 GOOS=linux
RUN go build -trimpath -o /out/flyerbase-agent ./cmd/flyerbase-agent && \
    go build -trimpath -o /out/flyer-checker ./examples/flyer-triage/cmd/flyer-checker && \
    go build -trimpath -o /out/flyer-demo ./examples/flyer-triage/cmd/flyer-demo

FROM gcr.io/distroless/static:nonroot
COPY --from=build /out/ /
COPY examples/flyer-triage/agents /flyer-triage/agents
