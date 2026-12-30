#!/usr/bin/env bash
# Validate the edge manifests in deploy/gateway against Envoy Gateway:
#   1. kubeconform, strict, against the CRD schemas of the pinned release.
#   2. egctl's offline translator: it validates each resource against the
#      CRDs including their CEL rules, every route and policy must be
#      accepted, and the result must translate to xDS. It does not check that
#      backend Services exist.
# The same for what the env chart renders with edge.enabled: HTTPS on hosts of
# its own, one of them still without its certificate. With the example env go the
# routes that the Function controller makes for two public Functions, and with both
# the example that splits a function between Firebase and Flyerbase.
# Needs curl, helm, openssl, python3 with PyYAML, and network access to github.com.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=/dev/null
source "$ROOT/deploy/dev/versions.env"
# shellcheck source=hack/conform.sh
source "$ROOT/hack/conform.sh"
KUBECONFORM_VERSION=v0.7.0
WORK="${EDGE_CHECK_DIR:-$ROOT/.dev/edge-check}"
mkdir -p "$WORK/schemas" "$WORK/cache"
cd "$WORK"

fetch() { curl -fsSL --retry 3 "$@"; }
eg="https://github.com/envoyproxy/gateway/releases/download/$ENVOY_GATEWAY_VERSION"
[ -f "install-$ENVOY_GATEWAY_VERSION.yaml" ] || fetch -o "install-$ENVOY_GATEWAY_VERSION.yaml" "$eg/install.yaml"
if [ ! -x "egctl-$ENVOY_GATEWAY_VERSION" ]; then
  fetch "$eg/egctl_${ENVOY_GATEWAY_VERSION}_linux_amd64.tar.gz" | tar xz
  mv bin/linux/amd64/egctl "egctl-$ENVOY_GATEWAY_VERSION" && rm -rf bin
fi
kubeconform="./kubeconform-$KUBECONFORM_VERSION"
if [ ! -x "$kubeconform" ]; then
  fetch "https://github.com/yannh/kubeconform/releases/download/$KUBECONFORM_VERSION/kubeconform-linux-amd64.tar.gz" | tar xzO kubeconform > "$kubeconform"
  chmod +x "$kubeconform"
fi

# CRD schemas, with unknown fields rejected.
python3 - "install-$ENVOY_GATEWAY_VERSION.yaml" <<'PY'
import json, sys, yaml
def strict(o):
    if isinstance(o, dict):
        if o.get("type") == "object" and "properties" in o:
            o.setdefault("additionalProperties", False)
        for v in o.values():
            strict(v)
    elif isinstance(o, list):
        for v in o:
            strict(v)
for d in yaml.safe_load_all(open(sys.argv[1])):
    if not d or d.get("kind") != "CustomResourceDefinition":
        continue
    kind = d["spec"]["names"]["kind"].lower()
    for v in d["spec"]["versions"]:
        s = v.get("schema", {}).get("openAPIV3Schema")
        if s:
            strict(s)
            json.dump(s, open(f"schemas/{kind}_{v['name']}.json", "w"))
PY

helm template demo-dev "$ROOT/deploy/charts/flyerbase-env" -n fb-demo-dev -f "$ROOT/hack/edge-values.yaml" -s templates/edge.yaml > chart-edge.yaml
mapfile -t files < <(find "$ROOT/deploy/gateway" "$ROOT/deploy/charts/flyerbase-env/edge" chart-edge.yaml "$ROOT/deploy/dev/envoyproxy.yaml" "$ROOT/deploy/dev/seaweedfs.yaml" \
  "$ROOT/internal/functions/testdata/public/routes.yaml" -name '*.yaml' ! -name kustomization.yaml | sort)
conform "$kubeconform" -strict -summary -skip Certificate -cache cache \
  -schema-location 'schemas/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json' -schema-location default \
  "${files[@]}"

# Offline translation of the base plus the example env, with stand-in
# Services. The offline translator does not see namespace labels, so the
# listener's namespace selector is widened to All for this check only.
[ -f chart-tls.crt ] || openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 365 -subj /CN=example.com \
  -keyout chart-tls.key -out chart-tls.crt 2>/dev/null
python3 - "$ROOT/deploy/gateway" <<'PY'
import base64, sys, yaml, pathlib
root = pathlib.Path(sys.argv[1])
docs = []
for f in ["gatewayclass.yaml", "gateway.yaml"]:
    docs += [d for d in yaml.safe_load_all(open(root / f)) if d]
base = list(docs)
envns = yaml.safe_load(open(root / "env/kustomization.yaml"))["namespace"]
envdir = root / "../charts/flyerbase-env/edge"
docs.append(yaml.safe_load(open(root / "env/namespace.yaml")))
for f in yaml.safe_load(open(envdir / "kustomization.yaml"))["resources"]:
    for d in yaml.safe_load_all(open(envdir / f)):
        if d:
            d["metadata"]["namespace"] = envns
            docs.append(d)
docs += [d for d in yaml.safe_load_all(open(root / "../../internal/functions/testdata/public/routes.yaml")) if d]
# The split of one function, and what the controller makes for its public side.
def split():
    out = [d for d in yaml.safe_load_all(open(root / "function-split/split.yaml")) if d]
    hello = next(d for d in docs if d["kind"] == "Backend" and d["metadata"]["name"] == "function-hello")
    out.append({**hello, "metadata": {"name": "function-checkout"}})
    for d in out:
        d["metadata"]["namespace"] = envns
    return out
for d in split():
    if d["kind"] == "HTTPRoute": # this env is on the Gateway itself
        api = next(r for r in docs if r["kind"] == "HTTPRoute")["spec"]
        d["spec"] |= {k: api[k] for k in ["parentRefs", "hostnames"]}
        for ref in d["spec"]["rules"][0]["backendRefs"]: # a side with 0 isn't in the result
            ref["weight"] = 50
    docs.append(d)
# The optional Firebase component's patches, applied to the example env so
# its provider is translated too (they are JSON patches that only add).
comp = yaml.safe_load(open(root / "firebase/kustomization.yaml"))
for p in comp["patches"]:
    for d in docs:
        if d["kind"] == p["target"]["kind"] and d["metadata"]["name"] == p["target"]["name"]:
            for op in yaml.safe_load(p["patch"]):
                assert op["op"] == "add" and op["path"].endswith("/-"), op
                node = d
                for key in op["path"].strip("/").split("/")[:-1]:
                    node = node[key]
                node.append(op["value"])
# Nor does it see a route's labels, so what a policy selects by them is named.
for p in docs:
    for sel in p.get("spec", {}).pop("targetSelectors", []) if p["kind"] == "SecurityPolicy" else []:
        found = [d["metadata"]["name"] for d in docs if d["kind"] == sel["kind"]
                 and sel["matchLabels"].items() <= d["metadata"].get("labels", {}).items()]
        assert found, f"nothing has the labels {sel['matchLabels']}"
        p["spec"]["targetRefs"] += [{"group": sel["group"], "kind": sel["kind"], "name": n} for n in found]
for d in base:
    if d["kind"] == "Gateway":
        d["spec"]["allowedListeners"]["namespaces"] = {"from": "All"}
        for l in d["spec"]["listeners"]:
            l["allowedRoutes"]["namespaces"] = {"from": "All"}
services = []
for name in ["flyerbase-data", "flyerbase-realtime", "flyerbase-storage", "flyerbase-auth", "flyerbase-config", "flyerbase-hosting", "flyerbase-messaging"]:
    services.append({"apiVersion": "v1", "kind": "Service",
                 "metadata": {"name": name, "namespace": envns},
                 "spec": {"clusterIP": "10.0.0.10", "ports": [{"name": "http", "port": 8080}] + (
                     [{"name": "deploy", "port": 8081}] if name in ("flyerbase-hosting", "flyerbase-config") else [])}})
services.append({"apiVersion": "v1", "kind": "Service",
             "metadata": {"name": "flyerbase-firestore", "namespace": envns},
             "spec": {"clusterIP": "10.0.0.11", "ports": [
                 {"name": "grpc", "port": 8091, "appProtocol": "kubernetes.io/h2c"},
                 {"name": "http", "port": 8092}]}})
yaml.safe_dump_all(docs + services, open("all.yaml", "w"))

# The chart's, with a certificate for every host but one.
chart = [d for d in yaml.safe_load_all(open("chart-edge.yaml")) if d] + split()
b64 = lambda f: base64.b64encode(open(f, "rb").read()).decode()
for d in chart:
    d["metadata"].setdefault("namespace", envns)
certificates = [d for d in chart if d["kind"] == "Certificate"]
assert len(certificates) == 4, certificates
for d in certificates:
    if d["spec"]["dnsNames"] != ["late.example.com"]:
        services.append({"apiVersion": "v1", "kind": "Secret", "type": "kubernetes.io/tls",
                         "metadata": {"name": d["spec"]["secretName"], "namespace": envns},
                         "data": {"tls.crt": b64("chart-tls.crt"), "tls.key": b64("chart-tls.key")}})
yaml.safe_dump_all(base + [d for d in chart if d["kind"] != "Certificate"] + services, open("chart-all.yaml", "w"))
PY
egctl="./egctl-$ENVOY_GATEWAY_VERSION"
"$egctl" x translate --from gateway-api --to gateway-api -f all.yaml > translated.yaml
"$egctl" x translate --from gateway-api --to xds -t all -f all.yaml > xds.yaml
"$egctl" x translate --from gateway-api --to gateway-api -f chart-all.yaml > chart-translated.yaml
"$egctl" x translate --from gateway-api --to xds -t all -f chart-all.yaml > chart-xds.yaml

python3 - <<'PY'
import sys, yaml

def statuses(file):
    bad, n = [], 0
    for d in yaml.safe_load_all(open(file)):
        for k, v in (d or {}).items():
            for r in v if isinstance(v, list) else []:
                if isinstance(r, dict) and "status" in r:
                    n += 1
                    walk(r["status"], f"{r.get('kind', k)} {r['metadata'].get('namespace', '')}/{r['metadata']['name']}", bad)
    return n, bad

def walk(o, where, bad):
    if isinstance(o, dict):
        if "attachedRoutes" in o:
            where += "/" + o["name"]
        if "conditions" in o and isinstance(o["conditions"], list):
            for c in o["conditions"]:
                # Conflicted is False when all is well.
                if c.get("status") == "False" and c.get("type") != "Conflicted":
                    bad.append(f"{where}: {c.get('type')} {c.get('reason')}: {c.get('message')}")
        for v in o.values():
            walk(v, where, bad)
    elif isinstance(o, list):
        for v in o:
            walk(v, where, bad)

n, bad = statuses("translated.yaml")
if bad:
    sys.exit("\n".join(bad))
print(f"egctl translate: {n} resources, every condition true")

# The host without a certificate is the only thing that waits.
n, bad = statuses("chart-translated.yaml")
late = [b for b in bad if "/late.example.com:" in b]
if not late or late != bad:
    sys.exit("\n".join(["the chart's edge:"] + bad))
xds = open("chart-xds.yaml").read()
hosts = {h for h in ["api.example.com", "www.example.com", "'*.sites.example.com'", "late.example.com"]
         if f"serverNames:\n                - {h}\n" in xds}
if hosts != {"api.example.com", "www.example.com", "'*.sites.example.com'"}:
    sys.exit(f"hosts served over HTTPS: {hosts}")
print(f"the chart's edge: {n} resources, served over HTTPS but for the host without a certificate")
PY
