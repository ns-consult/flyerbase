#!/bin/sh
# Run loadgen inside the cluster: ./loadgen.sh -n 200 -rate 50 -mode ok
name=loadgen-$(date +%s%N | tail -c 7)
kubectl -n spike run "$name" --image=spike/dispatcher:dev --image-pull-policy=IfNotPresent \
  --restart=Never --command -- /usr/local/bin/loadgen "$@" >/dev/null
kubectl -n spike wait --for=jsonpath='{.status.phase}'=Succeeded pod/"$name" --timeout=600s >/dev/null
kubectl -n spike logs "$name"
kubectl -n spike delete pod "$name" --wait=false >/dev/null
