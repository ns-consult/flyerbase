# shellcheck shell=bash
# Sourced by check-chart.sh and check-edge.sh.
#
# conform KUBECONFORM ARG... runs kubeconform, and runs it again when a schema didn't
# come. The schemas of Kubernetes' own kinds are on a server that turns a busy runner
# down now and then, and kubeconform gives up on one within a second. What came is in its
# cache, so the next try asks only for the rest.
conform() {
  local out rc pause
  for pause in 5 20 60 ""; do
    rc=0
    out=$("$@") || rc=$?
    if [ "$rc" = 0 ] || [ -z "$pause" ] || ! grep -q 'failed downloading schema' <<<"$out"; then break; fi
    echo "a schema didn't come, trying again in $pause seconds"
    sleep "$pause"
  done
  echo "$out"
  return "$rc"
}
