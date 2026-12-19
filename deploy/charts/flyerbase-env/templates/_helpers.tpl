{{/* Image reference for a service: repository/name, then @digest or :tag. */}}
{{- define "fb.image" -}}
{{- $d := index .root.Values.images.digests .name -}}
{{- if $d -}}
{{ .root.Values.images.repository }}/{{ .name }}@{{ $d }}
{{- else -}}
{{ .root.Values.images.repository }}/{{ .name }}:{{ .root.Values.images.tag }}
{{- end -}}
{{- end -}}

{{- define "fb.labels" -}}
app.kubernetes.io/name: {{ .name }}
app.kubernetes.io/part-of: flyerbase
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
helm.sh/chart: {{ .root.Chart.Name }}-{{ .root.Chart.Version }}
flyerbase.dev/project: {{ .root.Values.project }}
flyerbase.dev/env: {{ .root.Values.env }}
{{- end -}}

{{- define "fb.selector" -}}
app.kubernetes.io/name: {{ .name }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
{{- end -}}

{{/* Upper-case PROJECT_ENV, as in stream names. */}}
{{- define "fb.streamPrefix" -}}
FB_{{ .Values.project | upper | replace "-" "_" }}_{{ .Values.env | upper | replace "-" "_" }}
{{- end -}}

{{- define "fb.authArgs" -}}
{{- if .Values.auth.trustPayloadHeader }}
- -trust-payload-header
{{- else }}
- -issuer={{ required "auth.issuer is required" .Values.auth.issuer }}
{{- with .Values.auth.jwks }}
- -jwks={{ . }}
{{- end }}
{{- with .Values.auth.audience }}
- -audience={{ . }}
{{- end }}
{{- end }}
{{- end -}}

{{- define "fb.podSecurity" -}}
securityContext:
  runAsNonRoot: true
  seccompProfile:
    type: RuntimeDefault
{{- end -}}

{{- define "fb.containerSecurity" -}}
securityContext:
  allowPrivilegeEscalation: false
  readOnlyRootFilesystem: true
  capabilities:
    drop: [ALL]
{{- end -}}

{{- define "fb.otelEnv" -}}
{{- with .Values.otlpEndpoint }}
- name: OTEL_EXPORTER_OTLP_ENDPOINT
  value: {{ . | quote }}
{{- end }}
- name: OTEL_SERVICE_NAME
  value: {{ .name }}
{{- end -}}

{{- define "fb.pgSecret" -}}
{{- if .Values.postgres.create -}}
{{ .Release.Name }}-pg-app
{{- else -}}
{{ required "postgres.existingSecret is required when postgres.create is false" .Values.postgres.existingSecret }}
{{- end -}}
{{- end -}}

{{/* Pod annotations for Prometheus (deploy/observability/prometheus): the
port that serves /metrics. */}}
{{- define "fb.scrape" -}}
prometheus.io/scrape: "true"
prometheus.io/port: {{ . | quote }}
{{- end -}}
