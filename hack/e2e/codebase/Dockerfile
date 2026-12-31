# The functions of this folder on top of the Firebase bridge kit, for hack/e2e.sh.
# Like migrate/firebase-bridge/Dockerfile, and built from the repository root too.
FROM node:22-bookworm AS build
WORKDIR /src
COPY sdk/web sdk/web
RUN cd sdk/web && npm ci && npm run build && npm prune --omit=dev
COPY migrate/firebase-bridge migrate/firebase-bridge
RUN cd migrate/firebase-bridge && npm ci && npm run build && npm prune --omit=dev
COPY hack/e2e/codebase /app
# An app has these of its own; the kit's are the same versions.
RUN mv /app/env /app/.env && ln -s /src/migrate/firebase-bridge/node_modules /app/node_modules

FROM gcr.io/distroless/nodejs22-debian12
COPY --from=build /src /src
COPY --from=build /app /app
WORKDIR /src/migrate/firebase-bridge
USER nonroot
