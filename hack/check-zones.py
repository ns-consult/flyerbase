"""Check that no two copies of anything can be in one of three zones, and that draining
nodes takes one copy at a time. Arguments: files with what the charts render."""

import sys

import yaml

ZONE = "topology.kubernetes.io/zone"
docs = [d for f in sys.argv[1:] for d in yaml.safe_load_all(open(f)) if d]


def selects(selector, labels):
    return selector.items() <= labels.items()


def apart(pod):
    """Whether the scheduler refuses a second copy of pod in a zone while another has none."""
    labels, spec = pod["metadata"]["labels"], pod["spec"]
    for c in spec.get("topologySpreadConstraints", []):
        if (c["topologyKey"], c["whenUnsatisfiable"], c["maxSkew"]) == (ZONE, "DoNotSchedule", 1):
            if selects(c["labelSelector"]["matchLabels"], labels):
                return True
    rules = spec.get("affinity", {}).get("podAntiAffinity", {}).get("requiredDuringSchedulingIgnoredDuringExecution", [])
    return any(r["topologyKey"] == ZONE and selects(r["labelSelector"]["matchLabels"], labels) for r in rules)


wrong, several, single = [], [], []
budgets = [d["spec"] for d in docs if d["kind"] == "PodDisruptionBudget"]
autoscaled = {d["spec"]["scaleTargetRef"]["name"]: d["spec"]["minReplicas"] for d in docs if d["kind"] == "HorizontalPodAutoscaler"}
for d in docs:
    name = d["metadata"]["name"]
    if d["kind"] == "Cluster":
        a = d["spec"].get("affinity", {})
        if d["spec"]["instances"] < 2 or (a.get("podAntiAffinityType"), a.get("topologyKey")) != ("required", ZONE):
            wrong.append(f"{name}: Postgres is not in two zones")
        several.append(name)
    if d["apiVersion"].startswith("serving.knative.dev/") and d["kind"] == "Service":
        # Knative makes a Deployment of it, whose pods have this label.
        t = d["spec"]["template"]
        least = int(t["metadata"]["annotations"]["autoscaling.knative.dev/min-scale"])
        labels = {"serving.knative.dev/service": name}
        d = {"kind": "Deployment", "spec": {"replicas": least, "template": {"metadata": {"labels": labels}, "spec": t["spec"]}}}
    if d["kind"] not in ("Deployment", "StatefulSet"):
        continue
    replicas = autoscaled.get(name, d["spec"].get("replicas", 1))
    pod = d["spec"]["template"]
    covering = [b for b in budgets if selects(b["selector"]["matchLabels"], pod["metadata"]["labels"])]
    if replicas < 2:
        single.append(name)
        if covering:
            wrong.append(f"{name}: a budget for a single copy, so its node can't be drained")
        continue
    several.append(name)
    if not apart(pod):
        wrong.append(f"{name}: two of its {replicas} copies can be in one zone")
    # The operator of Postgres serves no requests: its copies elect a new leader.
    if name != "cnpg-cloudnative-pg" and [b.get("maxUnavailable") for b in covering] != [1]:
        wrong.append(f"{name}: a drain can take more than one of its copies at a time")
nats = [d["spec"]["replicas"] for d in docs if d["kind"] == "StatefulSet" and d["metadata"]["name"] == "nats"]
if nats != [3]:
    wrong.append(f"NATS has {nats} servers, not 3")
if wrong:
    sys.exit("\n".join(wrong))
print("in several zones:", ", ".join(sorted(several)))
print("one copy, started again elsewhere:", ", ".join(sorted(single)))
