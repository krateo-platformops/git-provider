{{/*
Expand the name of the chart.
*/}}
{{- define "git-provider.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "git-provider.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "git-provider.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "git-provider.labels" -}}
helm.sh/chart: {{ include "git-provider.chart" . }}
{{ include "git-provider.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "git-provider.selectorLabels" -}}
app.kubernetes.io/name: {{ include "git-provider.name" . | quote }}
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end }}

{{/*
Create the name of the service account to use
*/}}
{{- define "git-provider.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "git-provider.fullname" .) .Values.serviceAccount.name }}
{{- else if .Values.serviceAccount.name }}
{{- .Values.serviceAccount.name }}
{{- else }}
{{- fail "serviceAccount.name is required when serviceAccount.create is false: the ClusterRole is bound to it, and not to the namespace's default ServiceAccount" }}
{{- end }}
{{- end }}

{{/*
Refuse an entry of fromRef.resources that is not one namespaced kind. Secrets are never copied.
*/}}
{{- define "git-provider.checkFromRefResource" -}}
{{- $r := .resource | default "" }}
{{- $g := .apiGroup | default "" }}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $r) }}
{{- fail (printf "fromRef.resources: resource %q is not the lowercase plural name of one kind, such as deployments" $r) }}
{{- end }}
{{- if not (regexMatch "^([a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*)?$" $g) }}
{{- fail (printf "fromRef.resources: apiGroup %q is not the name of one API group, such as apps (empty for the core group)" $g) }}
{{- end }}
{{- if has $r (list "secret" "secrets") }}
{{- fail "fromRef.resources: a Secret is not copied into a repository, so it can't be listed" }}
{{- end }}
{{- $core := list "componentstatuses" "namespaces" "nodes" "persistentvolumes" }}
{{- $rbac := list "clusterroles" "clusterrolebindings" }}
{{- if or (and (eq $g "") (has $r $core)) (and (eq $g "rbac.authorization.k8s.io") (has $r $rbac)) }}
{{- fail (printf "fromRef.resources: %q is not namespaced, and only namespaced kinds are copied" $r) }}
{{- end }}
{{- end }}
