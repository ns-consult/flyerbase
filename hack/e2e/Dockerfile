# Packs one platform service, built on the host (hack/e2e-images.sh), for the
# kind e2e test. Production images are built with Cloud Native Buildpacks
# (.github/workflows/images.yml).
FROM gcr.io/distroless/static:nonroot
ARG CMD
COPY ${CMD} /service
ENTRYPOINT ["/service"]
