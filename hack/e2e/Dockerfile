# Builds one platform service for the kind e2e test (hack/e2e.sh). Production
# images are built with Cloud Native Buildpacks (.github/workflows/images.yml).
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG CMD
RUN CGO_ENABLED=0 go build -trimpath -o /service ./cmd/${CMD}

FROM gcr.io/distroless/static:nonroot
COPY --from=build /service /service
ENTRYPOINT ["/service"]
