#!/bin/bash
# Spike #423: pod start time (apply to first 200) and memory, container vs SpinApp.
# usage: pod-start.sh spin|container N   (images: see README.md)
export KUBECONFIG=/etc/rancher/k3s/k3s.yaml; K="k3s kubectl"
kind=$1; n=$2
for i in $(seq 1 $n); do
  name=b-$kind-$i
  if [ $kind = spin ]; then
    cat > ${TMPDIR:-/tmp}/wasm-spike-m.yaml <<Y
apiVersion: core.spinkube.dev/v1alpha1
kind: SpinApp
metadata: {name: $name}
spec: {image: "docker.io/local/wasm-hello:1", replicas: 1, executor: containerd-shim-spin}
Y
    port=80; path=/; sel=core.spinkube.dev/app-name=$name
  else
    cat > ${TMPDIR:-/tmp}/wasm-spike-m.yaml <<Y
apiVersion: apps/v1
kind: Deployment
metadata: {name: $name}
spec:
  replicas: 1
  selector: {matchLabels: {app: $name}}
  template:
    metadata: {labels: {app: $name}}
    spec:
      containers: [{name: c, image: "docker.io/local/go-hello:1", imagePullPolicy: IfNotPresent}]
Y
    port=8080; path=/; sel=app=$name
  fi
  t0=$(date +%s.%N)
  $K apply -f ${TMPDIR:-/tmp}/wasm-spike-m.yaml >/dev/null
  ip=""
  while true; do
    [ -z "$ip" ] && ip=$($K get pods -l $sel -o jsonpath='{.items[0].status.podIP}' 2>/dev/null)
    if [ -n "$ip" ] && [ "$(curl -s --noproxy '*' -m1 -o /dev/null -w '%{http_code}' http://$ip:$port$path)" = 200 ]; then break; fi
    sleep 0.05
  done
  t1=$(date +%s.%N)
  pod=$($K get pods -l $sel -o jsonpath='{.items[0].metadata.name}')
  uid=$($K get pod $pod -o jsonpath='{.metadata.uid}')
  sleep 2
  mem=$(cat /sys/fs/cgroup/memory/kubepods/besteffort/pod$uid/memory.usage_in_bytes 2>/dev/null || cat /sys/fs/cgroup/memory/kubepods/burstable/pod$uid/memory.usage_in_bytes 2>/dev/null)
  rss=$(cat /sys/fs/cgroup/memory/kubepods/besteffort/pod$uid/memory.stat 2>/dev/null | awk '/^total_rss /{print $2}')
  echo "$kind $i start_s=$(echo "$t1 - $t0" | bc) mem_bytes=$mem rss_bytes=$rss"
  $K delete -f ${TMPDIR:-/tmp}/wasm-spike-m.yaml --wait=true >/dev/null
done
