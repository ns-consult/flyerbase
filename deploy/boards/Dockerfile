# flyerbase-boards with git, which keeps the projects' code (internal/repos). Build from
# the repo root:
#   docker build -f deploy/boards/Dockerfile -t flyerbase-boards .
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/ ./cmd/flyerbase-boards

FROM alpine:3.25
RUN apk upgrade --no-cache && apk add --no-cache git
COPY --from=build /out/flyerbase-boards /usr/local/bin/
USER 65532:65532
ENTRYPOINT ["flyerbase-boards"]
