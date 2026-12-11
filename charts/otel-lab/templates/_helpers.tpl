{{/*
Shared names. The chart is installed into one namespace, so resources are not
prefixed with the release name: `kubectl -n otel-lab get svc` is readable, and a
student can type `prometheus-server:9090` in an endpoint without a DNS suffix.
*/}}
{{- define "otel-lab.namespace" -}}
{{ .Release.Namespace }}
{{- end -}}

{{/*
Annotations every shop-sim object carries. The data is synthesised; nothing
here should ever be mistaken for real traffic, including in a screenshot.
*/}}
{{- define "otel-lab.syntheticAnnotations" -}}
shop-sim.dev/synthetic: "true"
{{- end -}}

{{- define "otel-lab.commonLabels" -}}
app.kubernetes.io/part-of: otel-lab
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end -}}
