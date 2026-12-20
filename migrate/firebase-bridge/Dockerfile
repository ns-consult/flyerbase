# The image of the backfill Job and the parity CronJob. Build from the repository root:
#   docker build -f migrate/firebase-bridge/Dockerfile -t firebase-backfill .
FROM node:22-bookworm AS build
WORKDIR /src
COPY sdk/web sdk/web
RUN cd sdk/web && npm ci && npm run build && npm prune --omit=dev
COPY migrate/firebase-bridge migrate/firebase-bridge
RUN cd migrate/firebase-bridge && npm ci && npm run build && npm prune --omit=dev

FROM gcr.io/distroless/nodejs22-debian12
COPY --from=build /src /src
WORKDIR /src/migrate/firebase-bridge
USER nonroot
CMD ["dist/src/backfill-main.js"]
