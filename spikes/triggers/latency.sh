#!/bin/sh
# Commit N events at RATE/s; optionally run a chaos command DELAY seconds in;
# then report delivery and latency per function service.
#   ./latency.sh 1000 100
#   ./latency.sh 3000 100 10 "kubectl -n spike delete pod -l app=dispatcher --wait=false"
n=${1:-500}; rate=${2:-50}; delay=${3:-}; chaos=${4:-}; prefix=run$(date +%s)
dir=$(dirname "$0")
"$dir/loadgen.sh" -n "$n" -rate "$rate" -prefix "$prefix" > /tmp/loadgen.out &
if [ -n "$chaos" ]; then sleep "$delay"; echo "chaos at +${delay}s: $chaos"; sh -c "$chaos"; fi
wait
tail -1 /tmp/loadgen.out
sleep "${SETTLE:-20}"
for svc in $(kubectl -n spike get ksvc -o name | sed 's|.*/||' | grep '^fn-'); do
  kubectl -n spike logs -l serving.knative.dev/service="$svc" -c user-container --tail=-1 --prefix=false | grep "$prefix"
  # include logs of pods that were replaced during the run
  kubectl -n spike logs -l serving.knative.dev/service="$svc" -c user-container --tail=-1 --previous 2>/dev/null | grep "$prefix"
done | python3 "$dir/stats.py" "$n"
