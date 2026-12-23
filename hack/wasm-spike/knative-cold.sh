#!/bin/bash
# Spike #423: first request after scale to zero, through Kourier, for Knative Service NAME.
# usage: knative-cold.sh NAME N
export KUBECONFIG=/etc/rancher/k3s/k3s.yaml; K="k3s kubectl"; gw=$($K -n kourier-system get svc kourier-internal -o jsonpath={.spec.clusterIP}); name=$1
for i in $(seq 1 $2); do
  while [ -n "$($K get pods -l serving.knative.dev/service=$name -o name 2>/dev/null)" ]; do sleep 1; done
  sleep 2
  r=$(curl -s --noproxy '*' -m30 -o /dev/null -w '%{http_code} %{time_total}' -H "Host: $name.default.svc.cluster.local" -H 'ce-type: flyerbase.doc.v1.created' -d '{"a":1}' http://$gw/)
  w=$(curl -s --noproxy '*' -m30 -o /dev/null -w '%{time_total}' -H "Host: $name.default.svc.cluster.local" http://$gw/)
  echo "$name $i cold=$r warm=$w"
done
