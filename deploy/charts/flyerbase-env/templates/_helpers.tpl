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

{{- /*
Every pod's security settings. enableServiceLinks is off because Kubernetes
otherwise puts every Service of the namespace in each container's
environment. Knative makes two or more per revision, and at about 2,200 of
them no program starts any more: "argument list too long". Nothing here reads
those variables; the API server's KUBERNETES_SERVICE_HOST stays.
*/ -}}
{{- define "fb.podSecurity" -}}
enableServiceLinks: false
securityContext:
  runAsNonRoot: true
  seccompProfile:
    type: RuntimeDefault
{{- end -}}

{{- define "fb.zoneSpread" -}}
{{- /* Only pods of one revision count, so that a rollout can place its new ones.
  The nodes of a lost zone are tainted, and Honor leaves them out: otherwise
  the empty zone would keep the replacements from the zones that are left. */}}
{{- if .root.Values.zones.spread -}}
topologySpreadConstraints:
  - maxSkew: 1
    topologyKey: topology.kubernetes.io/zone
    whenUnsatisfiable: DoNotSchedule
    nodeTaintsPolicy: Honor
    labelSelector:
      matchLabels:
        {{- include "fb.selector" . | nindent 8 }}
    matchLabelKeys: [pod-template-hash]
{{- end -}}
{{- end -}}

{{- define "fb.authReplicas" -}}
{{- /* Without a keys Secret each replica would sign with its own key. */}}
{{- if .Values.auth.replicas }}{{ .Values.auth.replicas }}{{ else if .Values.auth.keysSecret }}2{{ else }}1{{ end }}
{{- end -}}

{{- define "fb.containerSecurity" -}}
securityContext:
  allowPrivilegeEscalation: false
  readOnlyRootFilesystem: true
  capabilities:
    drop: [ALL]
{{- end -}}

{{/* The env that every program of Flyerbase gets: where its traces go, and the
private CA that signs the object store's or the identity provider's
certificate (docs/encryption.md). */}}
{{- define "fb.otelEnv" -}}
{{- with .Values.otlpEndpoint }}
- name: OTEL_EXPORTER_OTLP_ENDPOINT
  value: {{ . | quote }}
{{- if $.Values.otlpMetrics }}
- name: OTEL_METRICS_EXPORTER
  value: otlp
{{- end }}
{{- end }}
- name: OTEL_SERVICE_NAME
  value: {{ .name }}
{{- with .Values.tls.caConfigMap }}
- name: FLYERBASE_CA
  valueFrom:
    configMapKeyRef:
      name: {{ . }}
      key: ca.crt
{{- end }}
{{- end -}}

{{/* The nkey that signs this env's services in to its own NATS account
(ADR-0022), and the CA that signs the NATS servers' certificates
(docs/encryption.md). Goes in the env of every container that gets -nats. */}}
{{- define "fb.natsEnv" -}}
{{- with .Values.nats.nkeySecret }}
- name: FLYERBASE_NATS_NKEY
  valueFrom:
    secretKeyRef:
      name: {{ . }}
      key: seed
{{- end }}
{{- with .Values.nats.tls.caConfigMap }}
- name: FLYERBASE_NATS_CA
  valueFrom:
    configMapKeyRef:
      name: {{ . }}
      key: ca.crt
{{- end }}
{{- end -}}

{{- define "fb.pgSecret" -}}
{{- if .Values.postgres.create -}}
{{ .Release.Name }}-pg-app
{{- else -}}
{{ required "postgres.existingSecret is required when postgres.create is false" .Values.postgres.existingSecret }}
{{- end -}}
{{- end -}}

{{/* The Secret whose ca.crt signs the database's certificate, or nothing
where it isn't checked. CloudNativePG writes {cluster}-ca. */}}
{{- define "fb.pgCASecret" -}}
{{- if not .Values.postgres.create -}}
{{ .Values.postgres.tls.caSecret }}
{{- else if .Values.postgres.tls.verify -}}
{{ .Release.Name }}-pg-ca
{{- end -}}
{{- end -}}

{{/* The database for a container that gets -pg=$(PG_URI), with fb.pgMount
and fb.pgVolume. */}}
{{- define "fb.pgEnv" -}}
- name: PG_URI
  valueFrom:
    secretKeyRef:
      name: {{ include "fb.pgSecret" . }}
      key: uri
{{- if include "fb.pgCASecret" . }}
- name: FLYERBASE_PG_CA_FILE
  value: /etc/flyerbase/pg-ca/ca.crt
{{- end }}
{{- end -}}

{{/* Not a subPath mount, so a new CA reaches the running pods. */}}
{{- define "fb.pgMount" -}}
{{- if include "fb.pgCASecret" . }}
- name: pg-ca
  mountPath: /etc/flyerbase/pg-ca
  readOnly: true
{{- end }}
{{- end -}}

{{- define "fb.pgVolume" -}}
{{- with include "fb.pgCASecret" . }}
- name: pg-ca
  secret:
    secretName: {{ . }}
    # Without the CA's key, which the operator keeps in the same Secret.
    items:
      - key: ca.crt
        path: ca.crt
{{- end }}
{{- end -}}

{{/* How long the service account token of a worker lives that gets this many
graceSeconds to finish. The kubelet renews a token when a fifth of its life
is left, and no more once the pod is told to stop, so that fifth has to
cover the grace. */}}
{{- define "fb.graceTokenSeconds" -}}
{{- max 3600 (mul 6 (add (int64 .) 30)) -}}
{{- end -}}

{{/* The Deployment of a program whose pods take turns (internal/standby).
In a rollout the new version's pod starts first, and the old one is told to
stop only once the new one is ready. So a version that can't start leaves the
old one at work, and one that can stands by until the old one is done. */}}
{{- define "fb.turnsStrategy" -}}
replicas: 1
strategy:
  type: RollingUpdate
  rollingUpdate:
    maxSurge: 1
    maxUnavailable: 0
{{- end -}}

{{/* The rights those pods need: to the Lease of the program's name, for the
ServiceAccount named account. The first pod creates the Lease, which RBAC
can't hold to a name. It isn't part of the chart, since a sync would undo what
the pods write in it. */}}
{{- define "fb.turnsRights" -}}
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: {{ .name }}-turns
  labels:
    {{- include "fb.labels" . | nindent 4 }}
rules:
  - apiGroups: ["coordination.k8s.io"]
    resources: ["leases"]
    verbs: ["create"]
  - apiGroups: ["coordination.k8s.io"]
    resources: ["leases"]
    resourceNames: [{{ .name | quote }}]
    verbs: ["get", "update"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: {{ .name }}-turns
  labels:
    {{- include "fb.labels" . | nindent 4 }}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: {{ .name }}-turns
subjects:
  - kind: ServiceAccount
    name: {{ .account }}
    namespace: {{ .root.Release.Namespace }}
{{- end -}}

{{/* Pod annotations for Prometheus (deploy/observability/prometheus): the
port that serves /metrics. */}}
{{- define "fb.scrape" -}}
prometheus.io/scrape: "true"
prometheus.io/port: {{ . | quote }}
{{- end -}}

{{/* The shares file (ADR-0019): each share with its collection's entity type from data.types. */}}
{{- define "fb.sharesJSON" -}}
{{- $out := list -}}
{{- range .Values.shares -}}
{{- $s := deepCopy . -}}
{{- if and (not (hasKey $s "type")) (hasKey ($.Values.data.types | default dict) $s.collection) -}}
{{- $_ := set $s "type" (index $.Values.data.types $s.collection) -}}
{{- end -}}
{{- $out = append $out $s -}}
{{- end -}}
{{- toJson $out -}}
{{- end -}}

{{- define "fb.sharesArg" -}}
{{- if .Values.shares }}
- -shares=/etc/flyerbase/shares/shares.json
{{- end }}
{{- end -}}

{{/* Not a subPath mount, so an edited ConfigMap reaches the running pods and the services reload it. */}}
{{- define "fb.sharesMount" -}}
{{- if .Values.shares }}
- name: shares
  mountPath: /etc/flyerbase/shares
  readOnly: true
{{- end }}
{{- end -}}

{{- define "fb.sharesVolume" -}}
{{- if .Values.shares }}
- name: shares
  configMap:
    name: {{ .Release.Name }}-shares
{{- end }}
{{- end -}}

{{/* An imported Firestore ruleset (rules.imported, docs/rules-firestore.md).
Every service that shapes rules requests reads its paths.json, from the
rules ConfigMap or from the signed bundle. */}}
{{- define "fb.rulesConfigMap" -}}
{{- .Values.rules.existingConfigMap | default (printf "%s-rules" .Release.Name) -}}
{{- end -}}

{{/* The ConfigMap with the index file, and nothing without one. */}}
{{- define "fb.indexesConfigMap" -}}
{{- if .Values.data.indexes }}{{ .Release.Name }}-indexes{{ else }}{{ .Values.data.indexesConfigMap }}{{ end -}}
{{- end -}}

{{- define "fb.importedArg" -}}
{{- if .Values.rules.imported }}
- -firestore-ruleset=/etc/flyerbase/rules{{ if .Values.rules.bundle.ref }}/live{{ end }}
{{- end }}
{{- end -}}

{{- define "fb.importedMount" -}}
{{- if .Values.rules.imported }}
- name: rules
  mountPath: /etc/flyerbase/rules
  readOnly: true
{{- end }}
{{- end -}}

{{- define "fb.importedVolume" -}}
{{- if .Values.rules.imported }}
- name: rules
  {{- if .Values.rules.bundle.ref }}
  emptyDir:
    sizeLimit: 64Mi
  {{- else }}
  configMap:
    name: {{ include "fb.rulesConfigMap" . }}
  {{- end }}
{{- end }}
{{- end -}}

{{/* Verifies and unpacks the bundle before the service starts. */}}
{{- define "fb.importedInit" -}}
{{- if and .Values.rules.imported .Values.rules.bundle.ref }}
initContainers:
  - name: ruleset
    image: {{ include "fb.image" (dict "root" . "name" "flyerbase-rules") }}
    imagePullPolicy: {{ .Values.images.pullPolicy }}
    args:
      - fetch
      - -bundle={{ .Values.rules.bundle.ref }}
      - -bundle-identity={{ .Values.rules.bundle.identity }}
      - -bundle-issuer={{ .Values.rules.bundle.issuer }}
      - -bundle-dir=/etc/flyerbase/rules
    resources:
      {{- toYaml .Values.resources | trim | nindent 6 }}
    {{- include "fb.containerSecurity" . | nindent 4 }}
    volumeMounts:
      - name: rules
        mountPath: /etc/flyerbase/rules
{{- end }}
{{- end -}}

{{/* paths.json is read at the start, so new files need new pods. */}}
{{- define "fb.importedChecksum" -}}
{{- if and .Values.rules.imported (not .Values.rules.bundle.ref) (not .Values.rules.existingConfigMap) }}
checksum/ruleset: {{ toJson .Values.rules.files | sha256sum }}
{{- end }}
{{- end -}}

{{- /* The Secret with a host's certificate: a given one, or cert-manager's. */ -}}
{{- define "fb.edgeSecret" -}}
{{- index .edge.tls.secrets .host | default (printf "edge-tls-%s" (.host | replace "*" "preview" | sha256sum | trunc 10)) -}}
{{- end -}}
