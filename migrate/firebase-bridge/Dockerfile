# The image of the backfill Job and the parity CronJob, and of the pod that runs the
# functions of hosted apps (flyerbase-app-functions, ADR-0025). Build from the repository root:
#   docker build -f migrate/firebase-bridge/Dockerfile -t firebase-backfill .
FROM node:22-trixie AS build
WORKDIR /src
COPY sdk/web sdk/web
RUN cd sdk/web && npm ci && npm run build && npm prune --omit=dev
COPY migrate/firebase-bridge migrate/firebase-bridge
RUN cd migrate/firebase-bridge && npm ci && npm run build && npm prune --omit=dev

# Node's own build, which has its security fixes on the day: distroless' image of Node 22
# was months behind.
FROM gcr.io/distroless/cc-debian13
COPY --from=build /usr/local/bin/node /nodejs/bin/node
COPY --from=build /src /src
WORKDIR /src/migrate/firebase-bridge
USER nonroot
ENTRYPOINT ["/nodejs/bin/node"]
CMD ["dist/src/backfill-main.js"]
