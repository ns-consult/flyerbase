# Build from the repo root: docker build -f spikes/triggers/functions/go/Dockerfile .
FROM golang:1.27 AS build
WORKDIR /src
COPY . .
WORKDIR /src/spikes/triggers
RUN CGO_ENABLED=0 go build -o /fn ./functions/go

FROM gcr.io/distroless/static:nonroot
COPY --from=build /fn /fn
ENTRYPOINT ["/fn"]
