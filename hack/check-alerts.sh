#!/usr/bin/env bash
# Checks Prometheus' configuration and alerting rules, and runs the rules'
# tests (deploy/observability/prometheus), and the configuration of Alertmanager,
# the queries of the dashboard and those of the objectives in the docs. Uses
# promtool and amtool if they are installed, and otherwise those in the images
# that the deployments name.
set -euo pipefail
cd "$(dirname "$0")/../deploy/observability/prometheus"
promtool=(promtool)
if ! command -v promtool >/dev/null; then
  image=$(sed -n 's/^ *image: *\(quay.io\/prometheus\/prometheus:.*\)$/\1/p' prometheus.yaml)
  promtool=(docker run --rm -i -v "$PWD:/etc/prometheus:ro" -w /etc/prometheus --entrypoint promtool "$image")
fi
amtool=(amtool)
if ! command -v amtool >/dev/null; then
  image=$(sed -n 's/^ *image: *\(quay.io\/prometheus\/alertmanager:.*\)$/\1/p' ../alertmanager/alertmanager.yaml)
  amtool=(docker run --rm -v "$PWD/..:/observability:ro" -w /observability/alertmanager --entrypoint amtool "$image")
fi
# Not the files the configuration names: they are only there in the pod.
"${promtool[@]}" check config --syntax-only prometheus.yml
"${promtool[@]}" check rules alerts.yml
"${promtool[@]}" test rules alerts_test.yml alerts_services_test.yml

(cd ../alertmanager && "${amtool[@]}" check-config alertmanager.yml ../alertmanager-slack/alertmanager.yml)
# Both send the same alerts at the same times.
same() { sed -n '/^route:/,$p' "$1" | sed '/^receivers:/,/^# What follows/d; s/receiver: .*/receiver:/'; }
diff <(same ../alertmanager/alertmanager.yml) <(same ../alertmanager-slack/alertmanager.yml)

# The rules about log lines.
vmalert=(vmalert -rule=../logs-alerts/rules.yml)
if ! command -v vmalert >/dev/null; then
  image=$(sed -n 's/^ *image: *\(docker.io\/victoriametrics\/vmalert:.*\)$/\1/p' ../logs-alerts/vmalert.yaml)
  vmalert=(docker run --rm -v "$PWD/..:/observability:ro" "$image" -rule=/observability/logs-alerts/rules.yml)
fi
"${vmalert[@]}" -dryRun -loggerLevel=ERROR

# A query with a mistake in it is an error of a rule too. Grafana fills in its variables.
queries() {
  jq -r '.panels[].targets[].expr | gsub("\\$__rate_interval"; "5m") | gsub("\\$namespace"; "fb-.+")' ../dashboards/flyerbase.json
  awk '/^```promql/ {on = 1; q = ""; next} /^```/ {if (on) print q; on = 0} on {q = q " " $0}' ../../../docs/observability.md
}
queries | jq -R . | jq -s '{groups: [{name: "queries", rules: [to_entries[] | {record: "query:\(.key)", expr: .value}]}]}' |
  "${promtool[@]}" check rules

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
