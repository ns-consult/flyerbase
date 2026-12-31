# Reads Jaeger's answer (api_v3) and says which trace shows a whole write: the write's
# own span, the rules' answer below it, and the projection's span as its child. Its
# resource must name the environment, which only the collector adds.
[.[].result.resourceSpans[]? | (.resource.attributes // [] | map({key, value: .value.stringValue}) | from_entries) as $from |
  .scopeSpans[]?.spans[] | {traceId, spanId, parentSpanId, name, $from}] | group_by(.traceId)[] |
(map({key: .spanId, value: .}) | from_entries) as $byId |
def above: [recurse($byId[.parentSpanId // ""] // empty) | .spanId];
. as $spans | $spans[] | select(.name == "dataapi.write") | . as $write |
select($write.from.project == "demo" and $write.from.env == "dev" and ($write.from["service.instance.id"] // "" | startswith("flyerbase-"))) |
select(any($spans[]; .name == "rules.evaluate" and (above | index($write.spanId)))) |
select(any($spans[]; .name == "projection.materialize" and .parentSpanId == $write.spanId)) |
.traceId
