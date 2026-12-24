#!/usr/bin/env bash
# Validate the edge manifests in deploy/gateway against Envoy Gateway:
#   1. kubeconform, strict, against the CRD schemas of the pinned release.
#   2. egctl's offline translator: it validates each resource against the
#      CRDs including their CEL rules, every route and policy must be
#      accepted, and the result must translate to xDS. It does not check that
#      backend Services exist.
# Needs curl, python3 with PyYAML, and network access to github.com.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=/dev/null
source "$ROOT/deploy/dev/versions.env"
KUBECONFORM_VERSION=v0.7.0
WORK="${EDGE_CHECK_DIR:-$ROOT/.dev/edge-check}"
mkdir -p "$WORK/schemas"
cd "$WORK"

fetch() { curl -fsSL --retry 3 "$@"; }
eg="https://github.com/envoyproxy/gateway/releases/download/$ENVOY_GATEWAY_VERSION"
[ -f "install-$ENVOY_GATEWAY_VERSION.yaml" ] || fetch -o "install-$ENVOY_GATEWAY_VERSION.yaml" "$eg/install.yaml"
if [ ! -x "egctl-$ENVOY_GATEWAY_VERSION" ]; then
  fetch "$eg/egctl_${ENVOY_GATEWAY_VERSION}_linux_amd64.tar.gz" | tar xz
  mv bin/linux/amd64/egctl "egctl-$ENVOY_GATEWAY_VERSION" && rm -rf bin
fi
if [ ! -x kubeconform ]; then
  fetch "https://github.com/yannh/kubeconform/releases/download/$KUBECONFORM_VERSION/kubeconform-linux-amd64.tar.gz" | tar xz kubeconform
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

mapfile -t files < <(find "$ROOT/deploy/gateway" "$ROOT/deploy/dev/envoyproxy.yaml" "$ROOT/deploy/dev/seaweedfs.yaml" -name '*.yaml' ! -name kustomization.yaml | sort)
# Only the core kinds' schemas come over the network, from a server that turns a busy
# runner down now and then. What came is kept, and the rest is asked for again.
mkdir -p cache
for pause in 5 20 60 ""; do
  rc=0
  ./kubeconform -strict -summary -cache cache \
    -schema-location 'schemas/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json' -schema-location default \
    "${files[@]}" > conform.log || rc=$?
  if [ "$rc" = 0 ] || [ -z "$pause" ] || ! grep -q 'failed downloading schema' conform.log; then break; fi
  echo "a schema didn't come, trying again in $pause seconds"
  sleep "$pause"
done
cat conform.log
[ "$rc" = 0 ]

# Offline translation of the base plus the example env, with stand-in
# Services. The offline translator does not see namespace labels, so the
# listener's namespace selector is widened to All for this check only.
python3 - "$ROOT/deploy/gateway" > all.yaml <<'PY'
import sys, yaml, pathlib
root = pathlib.Path(sys.argv[1])
docs = []
for f in ["gatewayclass.yaml", "gateway.yaml"]:
    docs += [d for d in yaml.safe_load_all(open(root / f)) if d]
envns = yaml.safe_load(open(root / "env/kustomization.yaml"))["namespace"]
for f in yaml.safe_load(open(root / "env/kustomization.yaml"))["resources"]:
    for d in yaml.safe_load_all(open(root / "env" / f)):
        if d and d["kind"] != "Namespace":
            d["metadata"]["namespace"] = envns
        if d:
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
for d in docs:
    if d["kind"] == "Gateway":
        for l in d["spec"]["listeners"]:
            l["allowedRoutes"]["namespaces"] = {"from": "All"}
for name in ["flyerbase-data", "flyerbase-realtime", "flyerbase-storage", "flyerbase-auth", "flyerbase-config", "flyerbase-hosting", "flyerbase-messaging"]:
    docs.append({"apiVersion": "v1", "kind": "Service",
                 "metadata": {"name": name, "namespace": envns},
                 "spec": {"clusterIP": "10.0.0.10", "ports": [{"name": "http", "port": 8080}]}})
docs.append({"apiVersion": "v1", "kind": "Service",
             "metadata": {"name": "flyerbase-firestore", "namespace": envns},
             "spec": {"clusterIP": "10.0.0.11", "ports": [
                 {"name": "grpc", "port": 8091, "appProtocol": "kubernetes.io/h2c"},
                 {"name": "http", "port": 8092}]}})
yaml.safe_dump_all(docs, sys.stdout)
PY
egctl="./egctl-$ENVOY_GATEWAY_VERSION"
"$egctl" x translate --from gateway-api --to gateway-api -f all.yaml > translated.yaml
"$egctl" x translate --from gateway-api --to xds -t all -f all.yaml > xds.yaml

python3 - translated.yaml <<'PY'
import sys, yaml
bad = []
def walk(o, where):
    if isinstance(o, dict):
        if "conditions" in o and isinstance(o["conditions"], list):
            for c in o["conditions"]:
                if c.get("status") == "False":
                    bad.append(f"{where}: {c.get('type')} {c.get('reason')}: {c.get('message')}")
        for v in o.values():
            walk(v, where)
    elif isinstance(o, list):
        for v in o:
            walk(v, where)
n = 0
for d in yaml.safe_load_all(open(sys.argv[1])):
    if not d:
        continue
    for k, v in d.items():
        for r in v if isinstance(v, list) else []:
            if isinstance(r, dict) and "status" in r:
                n += 1
                walk(r["status"], f"{r.get('kind', k)} {r['metadata'].get('namespace', '')}/{r['metadata']['name']}")
if bad:
    print("\n".join(bad))
    sys.exit(1)
print(f"egctl translate: {n} resources, every condition true")
PY
