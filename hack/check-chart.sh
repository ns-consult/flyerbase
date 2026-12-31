#!/usr/bin/env bash
# Lint the flyerbase-env Helm chart and validate what it renders with
# kubeconform: the defaults plus a production-like and the e2e values.
# CloudNativePG's Cluster and our Function have no schema here and are skipped.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=hack/conform.sh
source "$ROOT/hack/conform.sh"
KUBECONFORM_VERSION=v0.7.0
CHART="$ROOT/deploy/charts/flyerbase-env"
WORK="${CHART_CHECK_DIR:-$ROOT/.dev/chart-check}"
KUBECONFORM="$WORK/kubeconform-$KUBECONFORM_VERSION"
mkdir -p "$WORK/cache"
if [ ! -x "$KUBECONFORM" ]; then
  curl -fsSL --retry 3 "https://github.com/yannh/kubeconform/releases/download/$KUBECONFORM_VERSION/kubeconform-linux-amd64.tar.gz" | tar xzO kubeconform > "$KUBECONFORM"
  chmod +x "$KUBECONFORM"
fi

render() { helm template demo-dev "$CHART" -n fb-demo-dev "$@"; }
check() {
  cat > "$WORK/rendered.yaml"
  conform "$KUBECONFORM" -cache "$WORK/cache" -strict -summary -skip Cluster,HTTPRoute,ObjectStore,ScheduledBackup,Function,SandboxTemplate,SandboxWarmPool -kubernetes-version 1.36.0 "$WORK/rendered.yaml"
}

helm lint --strict "$CHART" --set rules.files.a=b --set storage.bucket=b
echo "-- production-like"
render --set-file 'rules.files.schema\.cedarschema=examples/flyer-triage/rules/schema.cedarschema' \
  --set storage.bucket=flyers --set data.types.events=Event --set data.approvals=approvals \
  --set archive.enabled=true --set realtime.autoscaling.enabled=true --set 'realtime.wsOrigins={app.flyer-base.com}' \
  --set-file data.indexes=<(echo '{"indexes": []}') | check
# Logs are given out only where the log store is named.
LOGS=$(render -f "$ROOT/hack/e2e/values.yaml")
grep -qF -- '-log-store=http://victoria-logs.observability:9428' <<<"$LOGS" || { echo "data.functionLogs.store doesn't reach the data service" >&2; exit 1; }
LOGS=$(render -f "$ROOT/hack/e2e/values.yaml" --set data.functionLogs.store=)
if grep -qF -- '-log-store=' <<<"$LOGS"; then echo "without data.functionLogs.store the data service gives out logs" >&2; exit 1; fi
# The diagnostic tools only where they are asked for.
grep -qF -- '- -diagnose' <<<"$LOGS" || { echo "data.diagnose doesn't reach the data service" >&2; exit 1; }
DG=$(render -f "$ROOT/hack/e2e/values.yaml" --set data.diagnose=false)
if grep -qF -- '- -diagnose' <<<"$DG"; then echo "without data.diagnose the data service serves the diagnostic tools" >&2; exit 1; fi
# An index file that somebody else manages (docs/deploy.md); one in the values goes first.
IX=$(render -f "$ROOT/hack/e2e/values.yaml" --set data.indexesConfigMap=mine)
[ "$(grep -cF 'name: mine' <<<"$IX")" = 2 ] && [ "$(grep -cF -- '-indexes=/etc/flyerbase/indexes/indexes.json' <<<"$IX")" = 2 ] ||
  { echo "data.indexesConfigMap isn't mounted in the data service and the archiver" >&2; exit 1; }
if render -f "$ROOT/hack/e2e/values.yaml" --set data.indexesConfigMap=mine --set-file data.indexes=<(echo '{"indexes": []}') | grep -qF 'name: mine'; then
  echo "data.indexesConfigMap wins over data.indexes" >&2; exit 1
fi
echo "-- minimal profile"
MIN=$(render -f "$CHART/values-minimal.yaml" --set rules.files.a=b --set auth.keysSecret=auth-keys)
check <<<"$MIN"
GOT=$(grep -A3 '^kind: Deployment' <<<"$MIN" | sed -n 's/^  name: //p' | sort | paste -sd' ')
[ "$GOT" = "flyerbase-auth flyerbase-data flyerbase-rules" ] || { echo "minimal profile runs: $GOT" >&2; exit 1; }
# Realtime is served by the data pods there, through the same Service name.
grep -q -- '- -realtime$' <<<"$MIN" || { echo "minimal profile: flyerbase-data without -realtime" >&2; exit 1; }
grep -A16 '^  name: flyerbase-realtime$' <<<"$MIN" | grep -q 'app.kubernetes.io/name: flyerbase-data' ||
  { echo "minimal profile: the flyerbase-realtime Service does not select the data pods" >&2; exit 1; }
if render -f "$ROOT/hack/e2e/values.yaml" --set rules.files.a=b | grep -q -- '- -realtime$'; then
  echo "default profile embeds realtime in flyerbase-data" >&2; exit 1
fi
if grep -qE '^  replicas: [^1]|^  instances: [^1]' <<<"$MIN"; then echo "minimal profile has more than one replica" >&2; exit 1; fi
echo "-- the profile for three zones"
ZONES=$(render -f "$ROOT/hack/edge-values.yaml" -f "$CHART/values-zones.yaml" --set auth.keysSecret=auth-keys --set edge.enabled=false --set realtime.autoscaling.enabled=true \
  --set archive.enabled=true)
check <<<"$ZONES"
# shellcheck source=deploy/dev/versions.env
source "$ROOT/deploy/dev/versions.env"
helm template nats nats --repo https://nats-io.github.io/k8s/helm/charts/ --version "$NATS_CHART_VERSION" -n nats \
  -f "$ROOT/deploy/dev/nats-values.yaml" -f "$ROOT/deploy/zones/nats-values.yaml" >"$WORK/zones-nats.yaml"
helm template cnpg cloudnative-pg --repo https://cloudnative-pg.github.io/charts --version "$CNPG_CHART_VERSION" -n cnpg-system \
  -f "$ROOT/deploy/zones/cnpg-values.yaml" >"$WORK/zones-cnpg.yaml"
[ "$(helm template barman-cloud plugin-barman-cloud --repo https://cloudnative-pg.github.io/charts --version "$BARMAN_CLOUD_CHART_VERSION" -n cnpg-system \
  -f "$ROOT/deploy/zones/barman-values.yaml" | grep -cF 'tolerationSeconds: 10')" = 2 ] || { echo "the backup plugin stays on a lost node for minutes" >&2; exit 1; }
cat >"$WORK/zones-env.yaml" <<<"$ZONES"
kustomize build "$ROOT/deploy/zones/identity" >"$WORK/zones-identity.yaml"
python3 -I "$ROOT/hack/check-zones.py" "$WORK"/zones-{env,nats,cnpg,identity}.yaml
if render -f "$ROOT/hack/edge-values.yaml" -f "$CHART/values-zones.yaml" --set postgres.instances=1 >/dev/null 2>&1; then
  echo "one Postgres instance passed for several zones" >&2; exit 1
fi
if grep -qF 'topology.kubernetes.io/zone' <<<"$(render -f "$ROOT/hack/edge-values.yaml")"; then echo "the default needs nodes with a zone" >&2; exit 1; fi
echo "-- a new auth config restarts the Auth API"
sums=$(for c in '{}' '{"maxHops":2}'; do
  render --set storage.bucket=b --set rules.files.a=b --set auth.deploy=true --set auth.issuer=https://auth.example \
    --set-file auth.config=<(echo "$c") -s templates/auth.yaml | grep 'checksum/config: '
done | sort -u | wc -l)
[ "$sums" = 2 ] || { echo "the Auth API keeps running with an old config" >&2; exit 1; }
echo "-- pages at another address, and names for the parts of a file's path"
PAGES=$(render --set storage.bucket=b --set rules.files.a=b --set auth.deploy=true --set auth.issuer=https://auth.example \
  --set 'corsOrigins={https://app.example.com,http://localhost:5173}' --set-json 'storage.paths=["/tenants/{tenantId}/{rest=**}","/users/{uid}/{name}"]')
check <<<"$PAGES"
[ "$(grep -cF -- '- -cors-origins=https://app.example.com,http://localhost:5173' <<<"$PAGES")" = 4 ] ||
  { echo "corsOrigins must reach data, realtime, storage and auth" >&2; exit 1; }
grep -qF -- '- "-paths=/tenants/{tenantId}/{rest=**},/users/{uid}/{name}"' <<<"$PAGES" || { echo "storage.paths did not render" >&2; exit 1; }
if render --set storage.bucket=b --set rules.files.a=b | grep -qE -- '-cors-origins|-paths='; then echo "-cors-origins or -paths rendered with none set" >&2; exit 1; fi
echo "-- rules lookups"
LOOK=$(render -f "$ROOT/hack/e2e/values.yaml" --set data.shards=4 -s templates/rules.yaml)
for want in '- -project=demo' '- -env=dev' '- -database=default' '- -shards=4'; do
  grep -qF -- "$want" <<<"$LOOK" || { echo "rules can't find the commit log: no $want" >&2; exit 1; }
done
echo "-- an imported Firestore ruleset"
IMP=(--set storage.bucket=b --set rules.imported=true)
FILES=(--set rules.files.a=b --set-json 'rules.files.paths\.json="{}"')
for embedded in false true; do
  OUT=$(render "${IMP[@]}" "${FILES[@]}" --set realtime.embedded=$embedded)
  check <<<"$OUT"
  # Everything that shapes a rules request, and the engine itself.
  want=$([ $embedded = true ] && echo 1 || echo 2)
  for f in '- -firestore-ruleset=/etc/flyerbase/rules' 'checksum/ruleset: '; do
    [ "$(grep -cF -- "$f" <<<"$OUT")" = "$want" ] || { echo "rules.imported: want $f in $want services" >&2; exit 1; }
  done
  [ "$(grep -cF -- 'mountPath: /etc/flyerbase/rules' <<<"$OUT")" = $((want + 1)) ] || { echo "rules.imported: the ruleset is not mounted everywhere" >&2; exit 1; }
  grep -q -- '- -imported$' <<<"$OUT" || { echo "rules.imported: the engine misses -imported" >&2; exit 1; }
done
# A ruleset of 400 KB still fits.
python3 -c 'print("// " + "x" * 400000)' > "$WORK/big.cedar"
render "${IMP[@]}" "${FILES[@]}" --set-file "rules.files.big\.cedar=$WORK/big.cedar" | check
BIG=reg.example/rules/app@sha256:$(printf '0%.0s' $(seq 64))
OUT=$(render "${IMP[@]}" --set rules.bundle.ref="$BIG" --set 'rules.bundle.identity=^x$')
check <<<"$OUT"
[ "$(grep -cF -- "- -bundle=$BIG" <<<"$OUT")" = 2 ] || { echo "rules.imported: data and realtime must both fetch the bundle" >&2; exit 1; }
[ "$(grep -cF -- '- -firestore-ruleset=/etc/flyerbase/rules/live' <<<"$OUT")" = 2 ] || { echo "rules.imported: data and realtime must read the bundle's files" >&2; exit 1; }
if render "${IMP[@]}" --set rules.files.a=b >/dev/null 2>&1; then echo "rules.imported rendered without paths.json" >&2; exit 1; fi
if render "${IMP[@]}" "${FILES[@]}" --set data.types.a=A >/dev/null 2>&1; then echo "rules.imported rendered with data.types" >&2; exit 1; fi
if render --set storage.bucket=b "${FILES[@]}" | grep -q -- '-imported\|-firestore-ruleset'; then echo "an ordinary ruleset is treated as an imported one" >&2; exit 1; fi
echo "-- rules bundle"
REF=reg.example/rules/app@sha256:$(printf '0%.0s' $(seq 64))
BUN=$(render -f "$ROOT/hack/e2e/values.yaml" --set rules.existingConfigMap= --set rules.files.a=b --set rules.bundle.ref=$REF --set 'rules.bundle.identity=^x$')
check <<<"$BUN"
for want in "- -rules-bundle=$REF" '- -bundle-identity=^x$' 'mountPath: /var/lib/flyerbase/bundles'; do
  grep -qF -- "$want" <<<"$BUN" || { echo "rules.bundle did not render $want" >&2; exit 1; }
done
if grep -q 'name: demo-dev-rules$' <<<"$BUN"; then echo "rules.bundle still renders the rules ConfigMap" >&2; exit 1; fi
if render -f "$ROOT/hack/e2e/values.yaml" --set rules.bundle.ref=$REF >/dev/null 2>&1; then
  echo "rules.bundle rendered without an identity" >&2; exit 1
fi
echo "-- e2e"
render -f "$ROOT/hack/e2e/values.yaml" | check
echo "-- demo"
render -f "$ROOT/hack/e2e/values.yaml" -f "$ROOT/hack/demo/values.yaml" --set-file auth.config=<(echo '{}') \
  --set-file 'modelgw.models.vision\.yaml=hack/demo/models/vision.yaml' | check
echo "-- state backup"
grep -qF -- '- -state-backup' <<<"$(render -f "$ROOT/hack/e2e/values.yaml" --set archive.enabled=true)" || { echo "archiver lacks -state-backup" >&2; exit 1; }
if render -f "$ROOT/hack/e2e/values.yaml" --set archive.enabled=true --set archive.state.enabled=false | grep -qF -- '-state-'; then
  echo "-state-backup rendered while off" >&2; exit 1
fi
echo "-- iceberg archive"
ICE=$(render -f "$ROOT/hack/e2e/values.yaml" --set archive.enabled=true --set archive.iceberg.enabled=true)
grep -qF -- '- -iceberg' <<<"$ICE" || { echo "archiver lacks -iceberg" >&2; exit 1; }
if render -f "$ROOT/hack/e2e/values.yaml" --set archive.enabled=true | grep -qF -- '- -iceberg'; then
  echo "iceberg rendered while off" >&2; exit 1
fi
echo "-- console"
CON=$(render -f "$ROOT/hack/e2e/values.yaml" -f "$ROOT/hack/demo/values.yaml" --set-file auth.config=<(echo '{}') \
  --set-file 'modelgw.models.vision\.yaml=hack/demo/models/vision.yaml' --set-file 'modelgw.swarms.flyer-triage\.yaml=examples/flyer-triage/swarm.yaml')
grep -qF -- '-swarms=/etc/flyerbase/swarms' <<<"$(grep -A40 'name: console$' <<<"$CON")" || { echo "console lacks -swarms" >&2; exit 1; }
check <<<"$CON"
RUNS=$(render -f "$ROOT/hack/e2e/values.yaml" --set console.runs.enabled=true)
grep -qF -- '- -runs' <<<"$RUNS" && grep -qF 'resources: ["swarmruns/status"]' <<<"$RUNS" || { echo "console.runs did not render -runs and the SwarmRun role" >&2; exit 1; }
if grep -qF 'swarmruns' <<<"$CON"; then echo "console may touch swarmruns while runs are off" >&2; exit 1; fi
PUB=$(render -f "$ROOT/hack/e2e/values.yaml" --set console.public.url=https://console.example --set console.public.issuer=https://id.example/realms/r)
check <<<"$PUB"
for want in 'name: http-80' 'targetPort: 8080' '- -public-url=https://console.example' '- -owners-file=/etc/flyerbase/console-access/owners' 'secretName: flyerbase-console-access'; do
  grep -qF -- "$want" <<<"$PUB" || { echo "console.public did not render $want" >&2; exit 1; }
done
VIS=$(render -f "$ROOT/hack/e2e/values.yaml" --set console.visits.url=http://goatcounter:8080 --set console.visits.site=example.com --set console.visits.tokenSecret=visits --set console.visits.cities=true)
check <<<"$VIS"
for want in '- -visits=http://goatcounter:8080' '- -visits-site=example.com' 'secretName: visits' '- -visits-cities=/var/lib/flyerbase/cities' 'sizeLimit: 600Mi'; do
  grep -qF -- "$want" <<<"$VIS" || { echo "console.visits did not render $want" >&2; exit 1; }
done
if grep -qF -- '-visits' <<<"$CON"; then echo "the console counts visits while that is off" >&2; exit 1; fi
if grep -qF 'console-access' <<<"$CON"; then echo "console mounts access secret while not public" >&2; exit 1; fi
if render -f "$ROOT/hack/e2e/values.yaml" --set console.public.url=https://console.example >/dev/null 2>&1; then
  echo "console.public.url without issuer rendered" >&2; exit 1
fi
if render -f "$ROOT/hack/e2e/values.yaml" --set console.enabled=false | grep -qF 'name: flyerbase-console'; then
  echo "console rendered while off" >&2; exit 1
fi
echo "-- NATS account"
NK=$(render -f "$ROOT/hack/e2e/values.yaml" --set nats.nkeySecret=flyerbase-nats)
check <<<"$NK"
# Every container that connects to NATS must sign in, or it can't start there.
[ "$(grep -cF -- '- -nats=' <<<"$NK")" = "$(grep -cF 'name: FLYERBASE_NATS_NKEY' <<<"$NK")" ] ||
  { echo "a service gets -nats without the env's nkey" >&2; exit 1; }
if render -f "$ROOT/hack/e2e/values.yaml" | grep -qF FLYERBASE_NATS_NKEY; then echo "nkey rendered without nats.nkeySecret" >&2; exit 1; fi
echo "-- NATS TLS"
NT=$(render -f "$ROOT/hack/e2e/values.yaml" -f "$ROOT/hack/demo/values.yaml" --set nats.tls.caConfigMap=nats-ca)
check <<<"$NT"
# One service without the CA would be refused by NATS, or worse, talk to it unencrypted.
[ "$(grep -cF -- '- -nats=' <<<"$NT")" = "$(grep -cF 'name: FLYERBASE_NATS_CA' <<<"$NT")" ] ||
  { echo "a service gets -nats without the CA" >&2; exit 1; }
if render -f "$ROOT/hack/e2e/values.yaml" | grep -qF FLYERBASE_NATS_CA; then echo "a CA rendered without nats.tls.caConfigMap" >&2; exit 1; fi
echo "-- a private CA"
CA=$(render -f "$ROOT/hack/e2e/values.yaml" -f "$ROOT/hack/demo/values.yaml" --set tls.caConfigMap=company-ca)
check <<<"$CA"
# Every service gets it: each may call the object store or fetch the keys of an issuer.
[ "$(grep -cF 'name: OTEL_SERVICE_NAME' <<<"$CA")" = "$(grep -cE 'name: FLYERBASE_CA$' <<<"$CA")" ] ||
  { echo "a service doesn't get the private CA" >&2; exit 1; }
if render -f "$ROOT/hack/e2e/values.yaml" | grep -qE 'name: FLYERBASE_CA$'; then echo "a private CA rendered without tls.caConfigMap" >&2; exit 1; fi
echo "-- Postgres TLS"
PT=$(render -f "$ROOT/hack/e2e/values.yaml" -f "$ROOT/hack/demo/values.yaml")
[ "$(grep -cF -- '- -pg=$(PG_URI)' <<<"$PT")" = "$(grep -cF 'value: /etc/flyerbase/pg-ca/ca.crt' <<<"$PT")" ] &&
  [ "$(grep -cF -- '- -pg=$(PG_URI)' <<<"$PT")" = "$(grep -cE 'secretName: .*-pg-ca$' <<<"$PT")" ] ||
  { echo "a service gets -pg without the database's CA" >&2; exit 1; }
if render -f "$ROOT/hack/e2e/values.yaml" --set postgres.tls.verify=false | grep -qF pg-ca; then echo "a CA rendered with postgres.tls.verify off" >&2; exit 1; fi
if render -f "$ROOT/hack/e2e/values.yaml" --set postgres.create=false --set postgres.existingSecret=mine | grep -qF pg-ca; then echo "a CA rendered for a database of one's own" >&2; exit 1; fi
render -f "$ROOT/hack/e2e/values.yaml" --set postgres.create=false --set postgres.existingSecret=mine --set postgres.tls.caSecret=my-ca | grep -qF 'secretName: my-ca' ||
  { echo "postgres.tls.caSecret did not render" >&2; exit 1; }
echo "-- shares"
SH=$(render -f "$ROOT/hack/e2e/values.yaml" --set data.types.products=Product \
  --set 'shares[0].name=catalog' --set 'shares[0].collection=products' --set 'shares[0].when=resource.published' \
  --set 'shares[0].to[0].project=shop' --set 'shares[0].to[0].env=prod' --set 'shares[0].to[0].issuer=https://auth.example')
check <<<"$SH"
[ "$(grep -cF -- '- -shares=/etc/flyerbase/shares/shares.json' <<<"$SH")" = 3 ] || { echo "data, realtime and rules must all get -shares" >&2; exit 1; }
grep -qF '"type":"Product"' <<<"$SH" || { echo "shares did not take the collection's type from data.types" >&2; exit 1; }
if grep -qF 'subPath: shares' <<<"$SH"; then echo "shares must not be a subPath mount, or edits never reach the pods" >&2; exit 1; fi
if render -f "$ROOT/hack/e2e/values.yaml" | grep -qF -- '-shares='; then echo "-shares rendered with no shares" >&2; exit 1; fi
echo "-- firestore"
FS=$(render -f "$ROOT/hack/e2e/values.yaml" --set firestore.enabled=true)
check <<<"$FS"
for want in '- -flyerbase=http://flyerbase-data:8080' '- -realtime=http://flyerbase-realtime:8080' '- "-database=(default)"' 'appProtocol: kubernetes.io/h2c'; do
  grep -qF -- "$want" <<<"$FS" || { echo "firestore lacks: $want" >&2; exit 1; }
done
if grep -qF -- '-emulator' <<<"$FS"; then echo "firestore rendered -emulator" >&2; exit 1; fi
if render -f "$ROOT/hack/e2e/values.yaml" | grep -qF 'name: flyerbase-firestore'; then
  echo "firestore rendered while off" >&2; exit 1
fi
FS3=$(render -f "$ROOT/hack/e2e/values.yaml" --set firestore.enabled=true --set firestore.replicas=3)
check <<<"$FS3"
for want in 'replicas: 3' '- -self=$(POD_IP):8092' '- -peers=flyerbase-firestore-peers' '- -nats=' 'kind: PodDisruptionBudget' 'clusterIP: None'; do
  grep -qF -- "$want" <<<"$FS3" || { echo "firestore with 3 replicas lacks: $want" >&2; exit 1; }
done
if grep -qE -- '-peers=|-self=' <<<"$FS" || grep -A3 'kind: PodDisruptionBudget' <<<"$FS" | grep -F 'name: flyerbase-firestore' >/dev/null; then echo "one firestore replica rendered peers or a PDB" >&2; exit 1; fi
echo "-- edge"
EV=(-f "$ROOT/hack/edge-values.yaml")
ED=$(render "${EV[@]}" -s templates/edge.yaml)
[ "$(grep -c '^kind: Certificate' <<<"$ED")" = 4 ] || { echo "the edge should ask for four certificates" >&2; exit 1; }
[ "$(grep -cF 'kind: ListenerSet' <<<"$ED")" = 13 ] || { echo "the listeners, all eleven routes and those of public Functions should be on the ListenerSet" >&2; exit 1; }
for want in 'issuer: https://api.example.com/auth' 'name: letsencrypt-dns' 'statusCode: 301' '- fb-demo-dev'; do
  grep -qF -- "$want" <<<"$ED" || { echo "the edge lacks: $want" >&2; exit 1; }
done
if grep -qF 'flyerbase.localhost' <<<"$ED"; then echo "the edge rendered the example's host" >&2; exit 1; fi
if render -f "$ROOT/hack/e2e/values.yaml" | grep -qE 'kind: (ListenerSet|HTTPRoute)'; then echo "the edge rendered while off" >&2; exit 1; fi
ED=$(render "${EV[@]}" --set messaging.enabled=false,edge.limits.data.caller=600 --set 'edge.tls.secrets.www\.example\.com=mine' -s templates/edge.yaml)
if grep -qE 'name: (flyerbase-)?messaging' <<<"$ED"; then echo "the edge routes to a service that is off" >&2; exit 1; fi
render "${EV[@]}" --set edge.limits.functions.address=7 -s templates/edge.yaml | grep -c 'address: 7$' >/dev/null || { echo "edge.limits.functions changed nothing" >&2; exit 1; }
grep -qF 'requests: 600' <<<"$ED" || { echo "edge.limits changed nothing" >&2; exit 1; }
[ "$(grep -c '^kind: Certificate' <<<"$ED")" = 3 ] || { echo "a host with a Secret of its own should need no certificate" >&2; exit 1; }
for bad in edge.apiHost= auth.issuer=https://auth.example.com edge.tls.issuer.name= edge.tls.wildcardIssuer.name= edge.apiHost=www.example.com \
  edge.limits.data.nobody=1 edge.limits.nothing.caller=1 edge.limits.functions.nobody=1 auth.trustPayloadHeader=true; do
  if render "${EV[@]}" --set "$bad" -s templates/edge.yaml >/dev/null 2>&1; then echo "the edge rendered with $bad" >&2; exit 1; fi
done
echo "-- postgres backups"
BK="$(render -f "$ROOT/hack/e2e/values.yaml" --set postgres.backup.enabled=true --set postgres.backup.destinationPath=gs://fb-backups/demo-dev)"
check <<<"$BK"
for want in 'retentionPolicy: "21d"' 'barmanObjectName: demo-dev-pg-backup' 'gkeEnvironment: true' 'kind: ScheduledBackup' 'prometheus.io/port: "9187"'; do
  grep -qF -- "$want" <<<"$BK" || { echo "backups lack: $want" >&2; exit 1; }
done
if render -f "$ROOT/hack/e2e/values.yaml" --set postgres.backup.enabled=true --set postgres.backup.destinationPath=gs://b/p --set postgres.backup.retentionDays=28 >/dev/null 2>&1; then
  echo "a 28 day retention past the erasure window rendered" >&2; exit 1
fi
render -f "$ROOT/hack/e2e/values.yaml" --set postgres.backup.enabled=true --set postgres.backup.destinationPath=gs://b/p --set postgres.backup.retentionDays=28 --set postgres.backup.allowPastErasureWindow=true >/dev/null
S3B=(-f "$ROOT/hack/e2e/values.yaml" --set postgres.backup.enabled=true --set postgres.backup.destinationPath=s3://b/p)
BK=$(render "${S3B[@]}" --set postgres.backup.s3.endpoint=http://s3:8333 --set postgres.backup.s3.region=eu-west-1 --set postgres.backup.credentialsSecret=keys \
  --set postgres.backup.serverName=demo-dev-pg-2 --set postgres.recovery.serverName=demo-dev-pg --set postgres.recovery.targetTime=2026-12-29T14:00:00Z)
check <<<"$BK"
for want in 'endpointURL: http://s3:8333' 'key: S3_SECRET_ACCESS_KEY' 'value: "eu-west-1"' 'serverName: demo-dev-pg-2' 'source: lost' 'targetTime: "2026-12-29T14:00:00Z"'; do
  grep -qF -- "$want" <<<"$BK" || { echo "S3 backups lack: $want" >&2; exit 1; }
done
if grep -qF -e 'initdb:' -e 'googleCredentials' <<<"$BK"; then echo "a recovered database also starts empty, or S3 backups name Google" >&2; exit 1; fi
grep -qF 'inheritFromIAMRole: true' <<<"$(render "${S3B[@]}")" || { echo "S3 backups without a Secret lack the IAM role" >&2; exit 1; }
if render "${S3B[@]}" --set postgres.recovery.serverName=demo-dev-pg >/dev/null 2>&1; then echo "a recovery into its own backup's folder rendered" >&2; exit 1; fi
if render -f "$ROOT/hack/e2e/values.yaml" --set postgres.recovery.serverName=demo-dev-pg >/dev/null 2>&1; then echo "a recovery without a bucket rendered" >&2; exit 1; fi
if grep -qF 'kind: ObjectStore' <<<"$(render -f "$ROOT/hack/e2e/values.yaml")"; then echo "backups rendered while off" >&2; exit 1; fi

echo "-- backup metrics"
# The alerts about copies are blind without them (deploy/observability/prometheus/alerts.yml).
AR=$(render -f "$ROOT/hack/e2e/values.yaml" --set archive.enabled=true | awk '/^# Source: .*templates\/archiver.yaml/{p=1} /^# Source: /&&!/archiver.yaml/{p=0} p')
grep -qF 'prometheus.io/scrape: "true"' <<<"$AR" || { echo "Prometheus does not read the archiver's metrics" >&2; exit 1; }
echo "-- erasure worker"
grep -qF -- '- -self-erasure' <<<"$(render -f "$ROOT/hack/e2e/values.yaml" --set auth.deploy=true --set auth.selfErasure=true --set archive.enabled=true --set archive.erasure.enabled=true)" || { echo "the Auth API lacks -self-erasure" >&2; exit 1; }
FILES=$(render -f "$ROOT/hack/e2e/values.yaml" --set auth.deploy=true --set auth.filesSecret=auth-files -s templates/auth.yaml)
grep -qF 'mountPath: /secrets' <<<"$FILES" && grep -qF 'secretName: auth-files' <<<"$FILES" || { echo "the Auth API lacks the files of auth.filesSecret" >&2; exit 1; }
if render -f "$ROOT/hack/e2e/values.yaml" --set auth.deploy=true --set auth.selfErasure=true >/dev/null 2>&1; then echo "self-service erasure rendered without the worker" >&2; exit 1; fi
grep -qF -- '- -erasure' <<<"$(render -f "$ROOT/hack/e2e/values.yaml" --set archive.enabled=true --set archive.erasure.enabled=true)" || { echo "archiver lacks -erasure" >&2; exit 1; }
grep -qF -- '- -erasure-storage-bucket=fb-demo-dev' <<<"$(render -f "$ROOT/hack/e2e/values.yaml" --set archive.enabled=true --set archive.erasure.enabled=true --set storage.bucket=fb-demo-dev)" || { echo "the erasure worker lacks the storage bucket" >&2; exit 1; }
KC="$(render -f "$ROOT/hack/e2e/values.yaml" --set archive.enabled=true --set archive.erasure.enabled=true --set archive.erasure.keycloak.issuer=https://id.example.com/realms/demo-dev --set archive.erasure.keycloak.clientSecret=kc-erasure)"
grep -qF -- '- -erasure-keycloak-issuer=https://id.example.com/realms/demo-dev' <<<"$KC" && grep -qF 'name: kc-erasure' <<<"$KC" || { echo "the erasure worker lacks the Keycloak admin client" >&2; exit 1; }
if grep -qF -- '- -erasure' <<<"$ICE"; then echo "erasure rendered while off" >&2; exit 1; fi
[ "$(grep -cF -- '-governance={\"users\":{\"personal\":{\"subject\":\"id\"}}}' <<<"$(render -f "$ROOT/hack/e2e/values.yaml" --set archive.enabled=true --set archive.erasure.enabled=true --set data.governance.users.personal.subject=id)")" = 2 ] || { echo "flyerbase-data and the erasure worker should both get the governance map" >&2; exit 1; }
echo "-- correlation budget"
CORR=$(render -f "$ROOT/hack/e2e/values.yaml" -f "$ROOT/hack/demo/values.yaml" --set-file auth.config=<(echo '{}') \
  --set-file 'modelgw.models.vision\.yaml=hack/demo/models/vision.yaml' --set modelgw.correlationBudget=200000)
grep -qF -- '-correlation-budget=200000' <<<"$CORR" || { echo "modelgw lacks -correlation-budget" >&2; exit 1; }
if render -f "$ROOT/hack/e2e/values.yaml" -f "$ROOT/hack/demo/values.yaml" --set-file auth.config=<(echo '{}') \
  --set-file 'modelgw.models.vision\.yaml=hack/demo/models/vision.yaml' | grep -qF -- '-correlation-budget'; then
  echo "correlation budget rendered while off" >&2; exit 1
fi
echo "-- swarm budgets"
SW=$(render -f "$ROOT/hack/e2e/values.yaml" -f "$ROOT/hack/demo/values.yaml" --set-file auth.config=<(echo '{}') \
  --set-file 'modelgw.models.vision\.yaml=hack/demo/models/vision.yaml' --set-file 'modelgw.swarms.triage\.yaml=examples/flyer-triage/swarm.yaml')
check <<<"$SW"
for want in '-swarms=/etc/flyerbase/swarms' 'kind: Swarm' 'mountPath: /etc/flyerbase/swarms'; do
  grep -qF -- "$want" <<<"$SW" || { echo "swarm values did not render $want" >&2; exit 1; }
done
echo "-- contract values (internal/contract golden)"
CON=$(render -f "$ROOT/hack/e2e/values.yaml" -f "$ROOT/internal/contract/testdata/tickets.golden.yaml" \
  --set rules.existingConfigMap= --set-file 'rules.files.schema\.cedarschema=examples/flyer-triage/rules/schema.cedarschema')
check <<<"$CON"
for want in 'notes=Note,tickets=Ticket' 'tickets.cedar: |' '"collectionGroup": "tickets"' 'name: flyerbase-tools' '"-governance={\"tickets\":{\"purpose\":[\"support\"],\"sensitivity\":\"internal\"}}"'; do
  grep -qF -- "$want" <<<"$CON" || { echo "contract values did not render $want" >&2; exit 1; }
done
echo "-- sandbox"
SBX=$(render -f "$ROOT/hack/e2e/values.yaml" --set sandbox.enabled=true)
check <<<"$SBX"
grep -qE -- '-servers=.*http://flyerbase-sandbox:8080/mcp' <<<"$SBX" || { echo "tool proxy does not allow the sandbox broker" >&2; exit 1; }
# flagd outlives flyerbase-config in a stopping pod, which still answers.
grep -A2 'preStop:' <<<"$(render -f "$ROOT/hack/e2e/values.yaml" -s templates/config.yaml)" | grep -q 'seconds: 15' ||
  { echo "flagd stops before flyerbase-config" >&2; exit 1; }
# A rollout lets the programs in progress, and the calls to them, finish.
for t in tools sandbox; do
  for want in '- -grace=180s' 'terminationGracePeriodSeconds: 210'; do
    grep -qF -- "$want" <<<"$(render -f "$ROOT/hack/e2e/values.yaml" --set sandbox.enabled=true -s templates/$t.yaml)" || { echo "$t lacks: $want" >&2; exit 1; }
  done
done
grep -qF 'runtimeClassName: gvisor' <<<"$SBX" || { echo "sandbox pods lack runtimeClassName" >&2; exit 1; }
if render -f "$ROOT/hack/e2e/values.yaml" --set sandbox.enabled=true --set tools.enabled=false >/dev/null 2>&1; then
  echo "sandbox rendered without the tool proxy" >&2; exit 1
fi
echo "-- checker"
CHK=(-f "$ROOT/hack/e2e/values.yaml" --set checker.enabled=true --set 'checker.problems={roadmap,docs}' --set checker.repository=https://github.com/acme/app)
check <<<"$(render "${CHK[@]}")"
# The e2e values turn the agents' sandbox on too, so look at the checker's own manifests.
CK=$(render "${CHK[@]}" -s templates/checker.yaml)
for want in '- -runner=sandbox' '- -sandbox-warm-pool=demo-dev-checker' '- -problems=roadmap,docs' '- -repository=https://github.com/acme/app' \
  'runtimeClassName: gvisor' 'automountServiceAccountToken: false' 'egress: []' 'audience: flyerbase-auth' \
  '- "-protect=problems/**"' '- -grace=3600s' 'terminationGracePeriodSeconds: 3630' 'expirationSeconds: 21780'; do
  grep -qF -- "$want" <<<"$CK" || { echo "checker lacks: $want" >&2; exit 1; }
done
grep -qF -- '- "-protect=b/*.go"' <<<"$(render "${CHK[@]}" --set 'checker.protect={a/**,b/*.go}')" || { echo "checker.protect not rendered" >&2; exit 1; }
# In a rollout the new pod starts before the old one stops, and they take
# turns by a lease. Each program has rights to its own only.
doc() { awk -v head="apiVersion: $1\nkind: $2\nmetadata:\n  name: $3\n" 'BEGIN { RS = "\n---\n" } index($0 "\n", head)'; }
turns() { # turns PROGRAM SERVICEACCOUNT MANIFESTS
  local d want
  d=$(doc apps/v1 Deployment "$1" <<<"$3")
  for want in 'replicas: 1' 'type: RollingUpdate' 'maxSurge: 1' 'maxUnavailable: 0' "- -lease=$1"; do
    grep -qF -- "$want" <<<"$d" || { echo "$1's pods don't take turns: no $want" >&2; exit 1; }
  done
  d=$(doc rbac.authorization.k8s.io/v1 Role "$1-turns" <<<"$3")
  for want in 'apiGroups: ["coordination.k8s.io"]' 'verbs: ["create"]' "resourceNames: [\"$1\"]" 'verbs: ["get", "update"]'; do
    grep -qF -- "$want" <<<"$d" || { echo "$1 lacks a right to its lease: $want" >&2; exit 1; }
  done
  d=$(doc rbac.authorization.k8s.io/v1 RoleBinding "$1-turns" <<<"$3")
  grep -qF "name: $1-turns" <<<"${d#*roleRef:}" && grep -qxF "    name: $2" <<<"${d#*subjects:}" || { echo "$2 isn't bound to $1-turns" >&2; exit 1; }
  [ "$(grep -cF 'resources: ["leases"]' <<<"$3")" = 2 ] || { echo "$1 has rights to other leases" >&2; exit 1; }
}
turns flyerbase-checker flyerbase-checker "$CK"
[ "$(grep -cF 'readOnlyRootFilesystem: true' <<<"$CK")" = 2 ] || { echo "the checker and its executor pods need read-only roots" >&2; exit 1; }
grep -A3 -F 'name: FLYERBASE_CHECK_MEMORY' <<<"$CK" | grep -qF 'resource: limits.memory' || { echo "the executor pods aren't told how much memory they have" >&2; exit 1; }
grep -A2 -xF '      dnsPolicy: None' <<<"$(doc extensions.agents.x-k8s.io/v1beta1 SandboxTemplate demo-dev-checker <<<"$CK")" | grep -qF 'nameservers: ["127.0.0.1"]' ||
  { echo "a check's program that looks up a name would wait for servers that it can't reach" >&2; exit 1; }
# Turning the checker on keeps no executor pod waiting unless warmPool says.
pool() { awk 'BEGIN { RS = "\n---\n" } /kind: SandboxWarmPool/ && /name: demo-dev-checker\n/'; }
grep -qF 'replicas: 0' <<<"$(pool <<<"$CK")" || { echo "the checker's warm pool isn't empty by default" >&2; exit 1; }
grep -qF 'replicas: 2' <<<"$(render "${CHK[@]}" --set checker.warmPool=2 | pool)" || { echo "checker.warmPool not rendered" >&2; exit 1; }
if grep -qE 'iam.gke.io|gcp-service-account' <<<"$CK"; then echo "the checker got cloud credentials" >&2; exit 1; fi
OFF=$(render -f "$ROOT/hack/e2e/values.yaml")
if grep -qF 'flyerbase-checker' <<<"$OFF"; then echo "checker rendered while off" >&2; exit 1; fi
for missing in "checker.problems=null" "checker.repository="; do
  if render "${CHK[@]}" --set "$missing" >/dev/null 2>&1; then echo "checker rendered with $missing" >&2; exit 1; fi
done
echo "-- lock assistant"
LA=("${CHK[@]}" --set desk.enabled=true --set modelgw.enabled=true --set lockAssistant.enabled=true --set 'lockAssistant.tasks={t1,t2}' \
  --set-file 'modelgw.models.lock-assistant\.yaml=examples/problems/models/lock-assistant.yaml')
check <<<"$(render "${LA[@]}")"
AS=$(render "${LA[@]}" -s templates/lockassistant.yaml)
for want in 'command: ["/usr/local/bin/flyerbase-lock-assistant"]' '- -problems=roadmap,docs' '- -tasks=t1,t2' '- -model=lock-assistant' '- -spec-tokens=200000' \
  '- -repository=https://github.com/acme/app' '- -runner=sandbox' '- -sandbox-warm-pool=demo-dev-checker' 'serviceAccountName: lock-assistant' \
  'name: flyerbase-checker' 'audience: flyerbase-auth' 'readOnlyRootFilesystem: true' \
  '- -grace=3600s' 'terminationGracePeriodSeconds: 3630' 'expirationSeconds: 21780'; do
  grep -qF -- "$want" <<<"$AS" || { echo "the lock assistant lacks: $want" >&2; exit 1; }
done
turns flyerbase-lock-assistant lock-assistant "$AS"
if grep -qE 'iam.gke.io|gcp-service-account' <<<"$AS"; then echo "the lock assistant got cloud credentials" >&2; exit 1; fi
# All its specs together are held to lockAssistant.tokens at the gateway, beside other agents' budgets.
grep -qF -- '"-budgets={\"lock-assistant\":600000,\"other\":5}"' <<<"$(render "${LA[@]}" --set modelgw.budgets.other=5 -s templates/modelgw.yaml)" ||
  { echo "lockAssistant.tokens isn't the gateway's budget for it" >&2; exit 1; }
# A rollout lets the calls in progress finish.
MGW=$(render "${LA[@]}" -s templates/modelgw.yaml)
for want in '- -grace=600s' 'terminationGracePeriodSeconds: 630'; do
  grep -qF -- "$want" <<<"$MGW" || { echo "the model gateway lacks: $want" >&2; exit 1; }
done
# Their tokens last through the grace, and an hour without one.
grep -qF 'expirationSeconds: 3600' <<<"$(render "${LA[@]}" --set lockAssistant.graceSeconds=0 -s templates/lockassistant.yaml)" ||
  { echo "a worker with no grace needs a token of an hour" >&2; exit 1; }
# Only while it is on may its pods reach the checker's executor pods.
[ "$(grep -cF 'app.kubernetes.io/name: flyerbase-lock-assistant' <<<"$(render "${LA[@]}" -s templates/checker.yaml)")" = 1 ] ||
  { echo "the executor pods don't let the lock assistant in" >&2; exit 1; }
if grep -qF 'lock-assistant' <<<"$(render "${CHK[@]}")"; then echo "the lock assistant rendered while off" >&2; exit 1; fi
for bad in lockAssistant.tasks=null lockAssistant.model=other checker.enabled=false desk.enabled=false; do
  if render "${LA[@]}" --set "$bad" >/dev/null 2>&1; then echo "the lock assistant rendered with $bad" >&2; exit 1; fi
done
echo "-- desk"
DSK=(-f "$ROOT/hack/e2e/values.yaml" --set desk.enabled=true)
check <<<"$(render "${DSK[@]}")"
DK=$(render "${DSK[@]}" -s templates/desk.yaml)
for want in '- -data=http://flyerbase-data:8080' '- -project=demo' '- -env=dev' '- -sweep=1m' '- -realtime=http://flyerbase-realtime:8080' \
  'audience: flyerbase-auth' 'automountServiceAccountToken: false' 'readOnlyRootFilesystem: true' 'kind: Service'; do
  grep -qF -- "$want" <<<"$DK" || { echo "desk lacks: $want" >&2; exit 1; }
done
if grep -qE 'iam.gke.io|gcp-service-account|-page-auth|-public-url' <<<"$DK"; then echo "the desk got cloud credentials or page flags it wasn't given" >&2; exit 1; fi
if grep -qF -- '-realtime=' <<<"$(render "${DSK[@]}" --set realtime.enabled=false -s templates/desk.yaml)"; then echo "the desk streams live feeds from a gateway that is off" >&2; exit 1; fi
PUB=$(render "${DSK[@]}" --set desk.pageAuth=https://auth.example.com --set desk.publicURL=https://console.example.com/desk -s templates/desk.yaml)
for want in '- -page-auth=https://auth.example.com' '- -public-url=https://console.example.com/desk'; do
  grep -qF -- "$want" <<<"$PUB" || { echo "desk lacks: $want" >&2; exit 1; }
done
CDK=$(render "${DSK[@]}" --set console.enabled=true --set console.desk=true -s templates/console.yaml)
grep -qF -- '- -desk=http://flyerbase-desk:8080' <<<"$CDK" || { echo "console.desk did not render -desk" >&2; exit 1; }
if grep -qF -- '- -auth=' <<<"$CDK" || grep -qF -- '-page-site-auth' <<<"$DK"; then echo "site sign-in for the desk rendered while the console isn't public" >&2; exit 1; fi
CDP=$(render "${DSK[@]}" --set console.enabled=true --set console.desk=true --set console.public.url=https://console.example --set console.public.issuer=https://id.example/realms/r -s templates/console.yaml -s templates/desk.yaml)
[ "$(grep -cE -- '- -auth=http' <<<"$CDP")" = 2 ] && grep -qF -- '- -page-site-auth=/auth' <<<"$CDP" || { echo "a public console did not sign the desk's pages in" >&2; exit 1; }
grep -qF 'prometheus.io/port: "9090"' <<<"$CDK" || { echo "the console's metrics must stay off its page port" >&2; exit 1; }
if render -f "$ROOT/hack/e2e/values.yaml" --set console.enabled=true --set console.desk=true >/dev/null 2>&1; then echo "console.desk rendered without desk.enabled" >&2; exit 1; fi
if grep -qF 'flyerbase-desk' <<<"$OFF"; then echo "desk rendered while off" >&2; exit 1; fi
grep -qF -- '-push-' <<<"$DK" && { echo "the desk sends alerts without a key" >&2; exit 1; }
DPU=$(render "${DSK[@]}" --set desk.push.secret=vapid --set desk.push.subject=https://example.com -s templates/desk.yaml)
for want in '- -push-key-file=/etc/flyerbase/push/vapid-key' '- -push-subject=https://example.com' 'secretName: vapid' 'optional: true'; do
  grep -qF -- "$want" <<<"$DPU" || { echo "desk lacks: $want" >&2; exit 1; }
done
if render "${DSK[@]}" --set desk.push.secret=vapid >/dev/null 2>&1; then echo "desk rendered a push key without a subject" >&2; exit 1; fi
for bad in "desk.publicURL=https://console.example.com/desk" "desk.googleClientID=x"; do
  if render "${DSK[@]}" --set "$bad" >/dev/null 2>&1; then echo "desk rendered $bad without desk.pageAuth" >&2; exit 1; fi
done
echo "-- shards"
SH=$(render -f "$ROOT/hack/e2e/values.yaml" --set data.shards=4 --set realtime.enabled=true --set archive.enabled=true --set archive.iceberg.enabled=true --set vectors.enabled=true \
  --set modelgw.enabled=true --set postgres.imageName=ghcr.io/cloudnative-pg/postgresql:16-standard-bookworm \
  --set-json 'vectors.specs=[{"collection":"events","fields":["title"],"model":"embeddings","dimensions":768}]')
check <<<"$SH"
[ "$(grep -cF -- '- -shards=4' <<<"$SH")" = 7 ] || { echo "data.shards did not render -shards on flyerbase-data, flyerbase-rules, the archiver, the vector indexer, the dispatcher, realtime and the console" >&2; exit 1; }
grep -qF -- '- -iceberg' <<<"$SH" || { echo "the archiver lost -iceberg with shards" >&2; exit 1; }
if render -f "$ROOT/hack/e2e/values.yaml" | grep -qF -- '-shards'; then echo "-shards rendered with one shard" >&2; exit 1; fi
echo "-- missing rules must fail"
if render --set storage.bucket=b >/dev/null 2>&1; then echo "rendered without rules" >&2; exit 1; fi
echo "-- hosting without a bucket"
DEP=$(render -f "$ROOT/hack/e2e/values.yaml" -s templates/hosting.yaml --set hosting.store=nats)
grep -q -- '-store=nats' <<<"$DEP" || { echo "hosting.store=nats is not passed on" >&2; exit 1; }
if grep -E 's3-|credentials|envFrom' <<<"$DEP"; then echo "hosting.store=nats still wants a bucket" >&2; exit 1; fi

echo "-- hosting without hosts must fail"
if render -f "$ROOT/hack/e2e/values.yaml" --set hosting.previewDomain= --set hosting.hosts=null >/dev/null 2>&1; then
  echo "rendered hosting without hosts or a preview domain" >&2; exit 1
fi
echo "-- the deploy API"
DEP=$(render -f "$ROOT/hack/e2e/values.yaml" -s templates/hosting.yaml)
for want in '-deploy-addr=:8081' '-issuer=http://flyerbase-auth' 'targetPort: deploy' 'mountPath: /tmp'; do
  grep -qF -- "$want" <<<"$DEP" || { echo "hosting.deployApi: missing $want" >&2; exit 1; }
done
if render -f "$ROOT/hack/e2e/values.yaml" -s templates/hosting.yaml --set hosting.deployApi=false | grep -E 'deploy-addr|8081|uploads'; then
  echo "the deploy API is there without hosting.deployApi" >&2; exit 1
fi
if render -f "$ROOT/hack/e2e/values.yaml" --set auth.trustPayloadHeader=true >/dev/null 2>&1; then echo "rendered the deploy API without token checks" >&2; exit 1; fi
for want in '-deploy-addr=:8081' 'targetPort: deploy' 'containerPort: 8081'; do
  grep -qF -- "$want" <<<"$(render -f "$ROOT/hack/e2e/values.yaml" -s templates/config.yaml)" || { echo "config.deployApi: missing $want" >&2; exit 1; }
done
if render "${EV[@]}" --set config.deployApi=false | grep -qE 'name: flags|value: /v1/flags/'; then echo "the edge routes to a deploy API that is off" >&2; exit 1; fi
echo "-- messaging without a provider must fail"
if render -f "$ROOT/hack/e2e/values.yaml" --set messaging.webPush.secret= >/dev/null 2>&1; then
  echo "rendered messaging without a provider" >&2; exit 1
fi
echo "-- hibernation"
render -f "$ROOT/hack/e2e/values.yaml" --set postgres.hibernate.enabled=true | check
if render -f "$ROOT/hack/e2e/values.yaml" --set postgres.hibernate.enabled=true --set postgres.create=false --set postgres.existingSecret=pg >/dev/null 2>&1; then
  echo "rendered hibernation without the chart's own Cluster" >&2; exit 1
fi
echo "-- tools proxy with agents"
TOOLS=(-f "$ROOT/hack/e2e/values.yaml" --set tools.enabled=true --set 'tools.servers={https://crm.example.com/mcp}'
  --set 'agents[0].name=a' --set 'agents[0].image=i' --set 'agents[0].program=/p' --set 'agents[0].manifest=/m'
  --set 'agents[0].trigger.storage.bucket=b')
render "${TOOLS[@]}" | check
render "${TOOLS[@]}" | grep -q -- '-tools-url=http://flyerbase-tools:8080' || { echo "agents miss -tools-url" >&2; exit 1; }
render "${TOOLS[@]}" | grep -q 'name: flyerbase-agents-egress' || { echo "no agent egress policy" >&2; exit 1; }
if render "${TOOLS[@]}" --set tools.restrictAgentEgress=false | grep -q 'name: flyerbase-agents-egress'; then
  echo "egress policy rendered with restrictAgentEgress=false" >&2; exit 1
fi
echo "-- tools without servers serve only the data tools"
NOSERVERS=$(render -f "$ROOT/hack/e2e/values.yaml" --set tools.enabled=true --set tools.servers=null --set sandbox.enabled=false -s templates/tools.yaml)
grep -q -- '-data=http://flyerbase-data:8080' <<<"$NOSERVERS" || { echo "tools miss -data" >&2; exit 1; }
if grep -q -- '-servers=' <<<"$NOSERVERS"; then echo "empty -servers rendered" >&2; exit 1; fi
echo "-- jobs"
JOBS=$(render -f "$ROOT/hack/e2e/values.yaml" --set jobs.enabled=true)
check <<<"$JOBS"
for want in '- -jobs-namespace=fb-demo-dev' '- -jobs' 'name: flyerbase-dispatcher-jobs'; do
  grep -qF -- "$want" <<<"$JOBS" || { echo "jobs render lacks $want" >&2; exit 1; }
done
NOJOBS=$(render -f "$ROOT/hack/e2e/values.yaml" --set jobs.enabled=false)
if grep -q -- '-jobs' <<<"$NOJOBS"; then echo "jobs rendered with jobs.enabled=false" >&2; exit 1; fi
if render -f "$ROOT/hack/e2e/values.yaml" --set jobs.enabled=true --set dispatcher.enabled=false >/dev/null 2>&1; then
  echo "rendered jobs without the dispatcher" >&2; exit 1
fi
echo "-- vectors"
VECTORS=(-f "$ROOT/hack/e2e/values.yaml" --set-file 'modelgw.models.e\.yaml=hack/demo/models/vision.yaml' --set modelgw.enabled=true
  --set vectors.enabled=true --set postgres.imageName=ghcr.io/cloudnative-pg/postgresql:16-standard-bookworm
  --set-json 'vectors.specs=[{"collection":"events","fields":["title","venue"],"model":"embeddings","dimensions":768}]')
render "${VECTORS[@]}" | check
VOUT=$(render "${VECTORS[@]}")
for want in '-vectors=/etc/flyerbase/vectors/vectors.json' 'CREATE EXTENSION IF NOT EXISTS vector' 'audience: flyerbase-auth' \
  'imageName: ghcr.io/cloudnative-pg/postgresql:16-standard-bookworm' '"collection":"events"'; do
  grep -qF -- "$want" <<<"$VOUT" || { echo "vectors render lacks $want" >&2; exit 1; }
done
grep -qF 'CREATE EXTENSION IF NOT EXISTS vector' <<<"$(render -f "$ROOT/hack/e2e/values.yaml" --set postgres.pgvector=true)" ||
  { echo "postgres.pgvector doesn't install pgvector" >&2; exit 1; }
# The indexer runs in one pod; every Data API replica serves search from the
# same specs, as the same workload.
INDEXER=$(awk '/^# Source: .*templates\/vectors.yaml/{p=1} /^# Source: /&&!/vectors.yaml/{p=0} p' <<<"$VOUT")
DATA=$(awk '/^# Source: .*templates\/data.yaml/{p=1} /^# Source: /&&!/data.yaml/{p=0} p' <<<"$VOUT")
grep -qF -- '-index-vectors' <<<"$INDEXER" || { echo "vectors indexer lacks -index-vectors" >&2; exit 1; }
if grep -qF -- '-index-vectors' <<<"$DATA"; then echo "flyerbase-data indexes vectors in every replica" >&2; exit 1; fi
for want in '-vectors=/etc/flyerbase/vectors/vectors.json' '-sa-token=/var/run/secrets/flyerbase/token' \
  'serviceAccountName: flyerbase-vectors' 'audience: flyerbase-auth'; do
  grep -qF -- "$want" <<<"$DATA" || { echo "flyerbase-data search lacks $want" >&2; exit 1; }
done
# Composite indexes and vector specs mount side by side.
render "${VECTORS[@]}" --set-json 'data.indexes="{\"indexes\":[]}"' | check
IOUT=$(render "${VECTORS[@]}" --set-json 'data.indexes="{\"indexes\":[]}"')
for want in 'mountPath: /etc/flyerbase/indexes' 'mountPath: /etc/flyerbase/vectors' '-indexes=/etc/flyerbase/indexes/indexes.json'; do
  grep -qF -- "$want" <<<"$IOUT" || { echo "indexes and vectors render lacks $want" >&2; exit 1; }
done
if render -f "$ROOT/hack/e2e/values.yaml" --set vectors.enabled=true >/dev/null 2>&1; then
  echo "rendered vectors without specs" >&2; exit 1
fi
if render "${VECTORS[@]}" --set modelgw.enabled=false >/dev/null 2>&1; then
  echo "rendered vectors without the model gateway" >&2; exit 1
fi
echo "-- the identity provider"
IDCHART=$ROOT/deploy/charts/flyerbase-identity
# Helm says on stderr that it follows the link to the backup's scripts.
identity() { helm template identity "$IDCHART" -n identity --set url=https://id.example.com "$@" 2>"$WORK/identity.err" || { cat "$WORK/identity.err" >&2; return 1; }; }
helm lint --strict "$IDCHART" --set url=https://id.example.com 2>/dev/null
ID=$(identity --set backup.enabled=true --set 'route.parentRefs[0].name=edge' --set-file "realms.demo-dev.file=$ROOT/deploy/identity/demo-dev-realm.json" \
  --set 'realms.demo-dev.secrets={keycloak-google}' --set-json 'realms.shop-dev.file="{\"realm\":\"shop-dev\"}"')
check <<<"$ID"
[ "$(grep -cE '^  name: keycloak-realm-(demo|shop)-dev$' <<<"$ID")" = 4 ] || { echo "each realm needs its file and its job" >&2; exit 1; }
if grep -q '/admin' <<<"$(grep -A20 'kind: HTTPRoute' <<<"$ID")"; then echo "the admin API goes through the gateway" >&2; exit 1; fi
# What deploy/identity runs: the same Keycloak, connected to its database in the same way, and the same backup.
for want in $(sed -n -e 's/^ *image: \(quay.*\)$/\1/p' -e 's/^ *value: \(jdbc:.*\)$/\1/p' "$ROOT/deploy/identity/keycloak.yaml") \
  $(sed -n 's/^ *image: \(.*\)$/\1/p' "$ROOT/deploy/identity/backup/cronjob.yaml") pg_dump; do
  grep -qF -- "$want" <<<"$ID" || { echo "the identity chart lacks $want of deploy/identity" >&2; exit 1; }
done
[ "$(kustomize build "$ROOT/deploy/identity/backup" | python3 -I "$ROOT/hack/check-same.py" CronJob keycloak-backup <(cat <<<"$ID"))" = same ] ||
  { echo "the identity chart's backup differs from deploy/identity/backup" >&2; exit 1; }
identity --set zones.spread=true >"$WORK/zones-idchart.yaml"
python3 -I "$ROOT/hack/check-zones.py" "$WORK"/zones-{env,nats,cnpg,idchart}.yaml
for bad in url= url=https://id.example.com/auth 'realms.a.file=\{\}' database.create=false; do
  if identity --set "$bad" >/dev/null 2>&1; then echo "the identity chart rendered with $bad" >&2; exit 1; fi
done
identity --set database.create=false --set database.external.url=jdbc:postgresql://db/kc --set database.external.secret=mine | check
echo "-- envs (deploy/envs)"
for dir in "$ROOT"/deploy/envs/*/; do
  [ -f "$dir/env.yaml" ] || continue
  project=$(sed -n 's/^project: *//p' "$dir/env.yaml")
  env=$(sed -n 's/^env: *//p' "$dir/env.yaml")
  [ "$(basename "$dir")" = "$project-$env" ] || { echo "$dir: folder must be named $project-$env" >&2; exit 1; }
  echo "$project-$env"
  helm template "$project-$env" "$CHART" -n "fb-$project-$env" -f "$dir/values.yaml" \
    --set "project=$project" --set "env=$env" | check
done
