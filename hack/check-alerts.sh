#!/usr/bin/env bash
# Checks Prometheus' configuration and alerting rules, and runs the rules'
# tests (deploy/observability/prometheus). Uses promtool if it is installed,
# and otherwise the one in the image that the deployment names.
set -euo pipefail
cd "$(dirname "$0")/../deploy/observability/prometheus"
promtool=(promtool)
if ! command -v promtool >/dev/null; then
  image=$(sed -n 's/^ *image: *\(quay.io\/prometheus\/prometheus:.*\)$/\1/p' prometheus.yaml)
  promtool=(docker run --rm -v "$PWD:/etc/prometheus:ro" -w /etc/prometheus --entrypoint promtool "$image")
fi
# Not the files the configuration names: they are only there in the pod.
"${promtool[@]}" check config --syntax-only prometheus.yml
"${promtool[@]}" check rules alerts.yml
"${promtool[@]}" test rules alerts_test.yml alerts_services_test.yml

# Each alert has a runbook that exists and names it, and is in the docs' table.
docs=../../../docs
anchors=$(sed -n 's/^## //p' "$docs/operations.md" | tr '[:upper:] ' '[:lower:]-' | tr -cd 'a-z0-9\n_-')
bad=0
while read -r alert url; do
  if [[ $url != https://github.com/ns-consult/flyerbase/blob/main/docs/operations.md#* ]] || ! grep -qxF -e "${url#*#}" <<<"$anchors"; then
    echo "$alert: its runbook_url is no section of docs/operations.md: $url" >&2
    bad=1
  fi
  for doc in operations observability; do
    if ! grep -qF -e "\`$alert\`" "$docs/$doc.md"; then
      echo "$alert: docs/$doc.md doesn't name it" >&2
      bad=1
    fi
  done
done < <(awk '$2 == "alert:" {if (a) print a, "none"; a = $3} $1 == "runbook_url:" {print a, $2; a = ""} END {if (a) print a, "none"}' alerts.yml)
exit "$bad"
