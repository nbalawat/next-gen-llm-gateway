{{/*
Common labels.
*/}}
{{- define "agent-mcp-llm-gateway.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{/*
Image tag (falls back to chart appVersion if not pinned).
*/}}
{{- define "agent-mcp-llm-gateway.imageTag" -}}
{{- default .Chart.AppVersion .Values.image.tag -}}
{{- end -}}

{{- define "agent-mcp-llm-gateway.image" -}}
{{- printf "%s/%s:%s" .Values.image.registry .Values.image.repository (include "agent-mcp-llm-gateway.imageTag" .) -}}
{{- end -}}
