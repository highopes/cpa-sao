{{- define "cpa.selector" -}}
app.kubernetes.io/name: cpa
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "cpa.labels" -}}
{{ include "cpa.selector" . }}
app.kubernetes.io/part-of: cpa-sao
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
{{- end -}}

{{- define "cpa.image" -}}
{{- $digest := required "image.digest is required" .Values.image.digest -}}
{{- if not (regexMatch "^sha256:[0-9a-f]{64}$" $digest) -}}{{- fail "image.digest must be sha256:<64 hex>; tags are not accepted" -}}{{- end -}}
{{ required "image.repository is required" .Values.image.repository }}@{{ $digest }}
{{- end -}}

{{- define "cpa.containerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop: ["ALL"]
{{- end -}}
