{{- define "id.labels" -}}
app.kubernetes.io/name: {{ .name }}
app.kubernetes.io/part-of: flyerbase
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
helm.sh/chart: {{ .root.Chart.Name }}-{{ .root.Chart.Version }}
{{- end -}}

{{- define "id.selector" -}}
app.kubernetes.io/name: {{ .name }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
{{- end -}}

{{- define "id.dbSecret" -}}
{{- if .Values.database.create }}keycloak-db-app{{ else }}{{ required "database.external.secret is needed without database.create" .Values.database.external.secret }}{{ end -}}
{{- end -}}

{{- define "id.dbCA" -}}
{{- if .Values.database.create }}keycloak-db-ca{{ else }}{{ .Values.database.external.caSecret }}{{ end -}}
{{- end -}}

{{- define "id.containerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities: {drop: [ALL]}
{{- end -}}
