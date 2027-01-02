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

{{/*
get on every kind in fromRef.resources, as rules of a role.
*/}}
{{- define "git-provider.fromRefRules" -}}
{{- range (.Values.fromRef).resources }}
{{- include "git-provider.checkFromRefResource" . }}

# fromRef.resources: a kind that a LocalResource may copy, besides ConfigMaps
- apiGroups: [{{ .apiGroup | default "" | quote }}]
  resources: [{{ .resource | quote }}]
  verbs: ["get"]
{{- end }}
{{- end }}

{{/*
The rules of one namespace in secretAccess: ConfigMaps, the named Secrets, the kinds in fromRef.resources.
Takes a dict: root, secrets (the names), all (true for every Secret).
A rule without resourceNames covers every Secret, so it is written for all only, and no names means no rule.
*/}}
{{- define "git-provider.secretAccessRules" -}}
- apiGroups: [""]
  resources: ["configmaps"]
  verbs: ["get"]
{{- if .all }}

# allSecrets: every Secret of this namespace
- apiGroups: [""]
  resources: ["secrets"]
  verbs: ["get"]
{{- else if .secrets }}

- apiGroups: [""]
  resources: ["secrets"]
  resourceNames:
    {{- range .secrets }}
    - {{ . | quote }}
    {{- end }}
  verbs: ["get"]
{{- end }}
{{- include "git-provider.fromRefRules" .root }}
{{- end }}

{{/*
The value secretAccess.mode, after a check of all of secretAccess: cluster or listed. Nothing set means cluster.
The schema checks the texts too, but it can be skipped.
*/}}
{{- define "git-provider.secretAccessMode" -}}
{{- $access := .Values.secretAccess }}
{{- if kindIs "invalid" $access }}{{ $access = dict }}{{ end }}
{{- if not (kindIs "map" $access) }}
{{- fail "secretAccess is not a map with mode and namespaces" }}
{{- end }}
{{- $mode := "cluster" }}
{{- if not (kindIs "invalid" $access.mode) }}{{ $mode = $access.mode }}{{ end }}
{{- if not (has $mode (list "cluster" "listed")) }}
{{- fail (printf "secretAccess.mode: %v is neither cluster nor listed" $mode) }}
{{- end }}
{{- $namespaces := $access.namespaces }}
{{- if kindIs "invalid" $namespaces }}{{ $namespaces = list }}{{ end }}
{{- if not (kindIs "slice" $namespaces) }}
{{- fail "secretAccess.namespaces is not a list" }}
{{- end }}
{{- $seen := dict }}
{{- range $namespaces }}
{{- if not (kindIs "map" .) }}
{{- fail (printf "secretAccess.namespaces: %v is not an entry with a name" .) }}
{{- end }}
{{- if not (and (kindIs "string" .name) (regexMatch "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$" (toString .name))) }}
{{- fail (printf "secretAccess.namespaces: the name %q is not the name of a namespace" (toString .name)) }}
{{- end }}
{{- if hasKey $seen .name }}
{{- fail (printf "secretAccess.namespaces: the namespace %q is listed twice. Put everything about it into one entry" .name) }}
{{- end }}
{{- $_ := set $seen .name true }}
{{- include "git-provider.checkSecretNames" (dict "where" (printf "secretAccess.namespaces, namespace %q" .name) "names" .secrets) }}
{{- if not (or (kindIs "invalid" .allSecrets) (kindIs "bool" .allSecrets)) }}
{{- fail (printf "secretAccess.namespaces, namespace %q: allSecrets is neither true nor false" .name) }}
{{- end }}
{{- if and .allSecrets .secrets }}
{{- fail (printf "secretAccess.namespaces, namespace %q: it has names in secrets and allSecrets: true. Keep one of them: the names for these Secrets only, or allSecrets for every Secret of the namespace" .name) }}
{{- end }}
{{- end }}
{{- $mode }}
{{- end }}

{{/*
Refuse a list of Secret names with anything in it that is not one. No list is fine.
*/}}
{{- define "git-provider.checkSecretNames" -}}
{{- $where := .where }}
{{- if not (or (kindIs "invalid" .names) (kindIs "slice" .names)) }}
{{- fail (printf "%s: secrets is not a list of names" $where) }}
{{- end }}
{{- range .names }}
{{- if not (and (kindIs "string" .) (le (len (toString .)) 253) (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" (toString .))) }}
{{- fail (printf "%s: %q is not the name of a Secret" $where (toString .)) }}
{{- end }}
{{- end }}
{{- end }}
