{{- define "gitdepo.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}{{ .Release.Name | trunc 63 | trimSuffix "-" }}{{- else -}}{{ printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" }}{{- end -}}
{{- end -}}

{{- define "gitdepo.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{ include "gitdepo.selector" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "gitdepo.selector" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "gitdepo.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}{{ default (include "gitdepo.fullname" .) .Values.serviceAccount.name }}{{- else -}}{{ default "default" .Values.serviceAccount.name }}{{- end -}}
{{- end -}}

{{- define "gitdepo.validateHA" -}}
{{- if .Values.ha.enabled }}
{{- if lt (int .Values.replicaCount) 2 }}{{ fail "ha.enabled needs replicaCount >= 2" }}{{ end }}
{{- $_ := required "ha.existingSecret (SECRET_KEY, JWT_SECRET, LFS_JWT_SECRET) is required with ha.enabled" .Values.ha.existingSecret }}
{{- if not (or .Values.ha.redis.existingSecret .Values.ha.redis.internal) }}{{ fail "ha.enabled needs ha.redis.existingSecret or ha.redis.internal" }}{{ end }}
{{- if and (not .Values.persistence.existingClaim) (not (has "ReadWriteMany" .Values.persistence.accessModes)) }}{{ fail "ha.enabled needs persistence.accessModes [ReadWriteMany]: every instance mounts the repositories" }}{{ end }}
{{- if not (has .Values.ha.storage.type (list "shared" "azureblob")) }}{{ fail "ha.storage.type must be shared or azureblob" }}{{ end }}
{{- if eq .Values.ha.storage.type "azureblob" }}
{{- $_ := required "ha.storage.azureBlob.endpoint is required" .Values.ha.storage.azureBlob.endpoint }}
{{- $_ := required "ha.storage.azureBlob.accountName is required" .Values.ha.storage.azureBlob.accountName }}
{{- end }}
{{- else if gt (int .Values.replicaCount) 1 }}
{{- fail "replicaCount > 1 needs ha.enabled" }}
{{- end }}
{{- end -}}

{{- define "gitdepo.redisName" -}}
{{ include "gitdepo.fullname" . | trunc 57 | trimSuffix "-" }}-redis
{{- end -}}

{{/* Not a superset of gitdepo.selector: the Service, PDB and anti-affinity of gitdepo must not select Redis. */}}
{{- define "gitdepo.redisSelector" -}}
app.kubernetes.io/name: {{ .Chart.Name }}-redis
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/* Environment of an instance of several: shared keys, Redis, storage and indexers. */}}
{{- define "gitdepo.haEnv" -}}
# app.ini of each instance, written from this environment at start: a shared one would race
- {name: GITEA_APP_INI, value: /run/forgejo/conf/app.ini}
- name: SECRET_KEY
  valueFrom: {secretKeyRef: {name: {{ .Values.ha.existingSecret }}, key: SECRET_KEY}}
- name: GITEA__OAUTH2__JWT_SECRET
  valueFrom: {secretKeyRef: {name: {{ .Values.ha.existingSecret }}, key: JWT_SECRET}}
- name: GITEA__SERVER__LFS_JWT_SECRET
  valueFrom: {secretKeyRef: {name: {{ .Values.ha.existingSecret }}, key: LFS_JWT_SECRET}}
{{- if .Values.ha.redis.internal }}
- {name: GITDEPO_REDIS_URL, value: "redis://{{ include "gitdepo.redisName" . }}:6379"}
{{- else }}
- name: GITDEPO_REDIS_URL
  valueFrom: {secretKeyRef: {name: {{ .Values.ha.redis.existingSecret }}, key: {{ .Values.ha.redis.secretKey }}}}
{{- end }}
- {name: GITEA__GLOBAL_LOCK__SERVICE_TYPE, value: redis}
- {name: GITEA__GLOBAL_LOCK__SERVICE_CONN_STR, value: "$(GITDEPO_REDIS_URL)/0"}
- {name: GITEA__QUEUE__TYPE, value: redis}
- {name: GITEA__QUEUE__CONN_STR, value: "$(GITDEPO_REDIS_URL)/1"}
- {name: GITEA__CACHE__ADAPTER, value: redis}
- {name: GITEA__CACHE__HOST, value: "$(GITDEPO_REDIS_URL)/2"}
- {name: GITEA__SESSION__PROVIDER, value: redis}
- {name: GITEA__SESSION__PROVIDER_CONFIG, value: "$(GITDEPO_REDIS_URL)/3"}
- {name: GITEA__INDEXER__ISSUE_INDEXER_TYPE, value: db}
{{- with .Values.ha.indexer.elasticsearchSecret }}
- {name: GITEA__INDEXER__REPO_INDEXER_ENABLED, value: "true"}
- {name: GITEA__INDEXER__REPO_INDEXER_TYPE, value: elasticsearch}
- name: GITEA__INDEXER__REPO_INDEXER_CONN_STR
  valueFrom: {secretKeyRef: {name: {{ . }}, key: url}}
{{- else }}
- {name: GITEA__INDEXER__REPO_INDEXER_ENABLED, value: "false"}
{{- end }}
{{- if eq .Values.ha.storage.type "azureblob" }}
- {name: GITEA__STORAGE__STORAGE_TYPE, value: azureblob}
- {name: GITEA__STORAGE__AZURE_BLOB_ENDPOINT, value: {{ .Values.ha.storage.azureBlob.endpoint | quote }}}
- {name: GITEA__STORAGE__AZURE_BLOB_ACCOUNT_NAME, value: {{ .Values.ha.storage.azureBlob.accountName | quote }}}
- {name: GITEA__STORAGE__AZURE_BLOB_CONTAINER, value: {{ .Values.ha.storage.azureBlob.container | quote }}}
{{- with .Values.ha.storage.azureBlob.existingSecret }}
- name: GITEA__STORAGE__AZURE_BLOB_ACCOUNT_KEY
  valueFrom: {secretKeyRef: {name: {{ . }}, key: accountKey}}
{{- end }}
{{- else }}
- {name: GITEA__STORAGE__SHARED, value: "true"}
{{- end }}
{{- end -}}

{{- define "gitdepo.validateGitPods" -}}
{{- if .Values.gitPods.enabled }}
{{- $_ := required "gitPods.existingSecret (TOKEN_KEY) is required with gitPods.enabled" .Values.gitPods.existingSecret }}
{{- if not (regexMatch "^[a-z]([-a-z0-9]{0,14}[a-z0-9])?$" .Release.Name) }}{{ fail "gitPods.enabled needs a release name of at most 16 characters starting with a letter: it starts the names of the Git pod objects" }}{{ end }}
{{- if .Values.gitPods.persistentVolumes }}
{{- if .Values.gitPods.storageClassName }}{{ fail "gitPods.storageClassName must be empty with gitPods.persistentVolumes" }}{{ end }}
{{- else }}
{{- $_ := required "gitPods.storageClassName is required with gitPods.enabled" .Values.gitPods.storageClassName }}
{{- if not (hasPrefix (printf "%s-" .Release.Namespace) .Values.gitPods.storageClassName) }}{{ fail (printf "gitPods.storageClassName must start with %s- (the release namespace)" .Release.Namespace) }}{{ end }}
{{- end }}
{{- if and (not .Values.ha.enabled) (not (has "ReadWriteMany" .Values.persistence.accessModes)) (not .Values.persistence.existingClaim) }}{{ fail "gitPods.enabled needs persistence.accessModes [ReadWriteMany]: the Git pods use the same storage" }}{{ end }}
{{- end }}
{{- end -}}

{{/* Environment of an instance with project Git pods: the controller's settings and the token key. */}}
{{- define "gitdepo.gitPodsEnv" -}}
- {name: GITEA__GIT_PODS__ENABLED, value: "true"}
- {name: GITEA__GIT_PODS__INSTANCE, value: {{ .Release.Name | quote }}}
- {name: GITEA__GIT_PODS__IMAGE, value: "{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}"}
{{- if .Values.gitPods.persistentVolumes }}
- {name: GITEA__GIT_PODS__PERSISTENT_VOLUMES, value: "true"}
{{- else }}
- {name: GITEA__GIT_PODS__STORAGE_CLASS, value: {{ .Values.gitPods.storageClassName | quote }}}
{{- end }}
- {name: GITEA__GIT_PODS__STORAGE_SIZE, value: {{ .Values.gitPods.storageSize | quote }}}
- {name: GITEA__GIT_PODS__RESOURCES, value: {{ .Values.gitPods.resources | toJson | quote }}}
- {name: GITEA__GIT_PODS__MAIN_URL, value: "http://{{ include "gitdepo.fullname" . }}-http.{{ .Release.Namespace }}.svc:{{ .Values.service.http.port }}/"}
- name: GITEA__GIT_PODS__TOKEN_KEY
  valueFrom: {secretKeyRef: {name: {{ .Values.gitPods.existingSecret }}, key: TOKEN_KEY}}
{{- end -}}
