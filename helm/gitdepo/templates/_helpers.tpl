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
{{- if .Values.ha.indexer.searchPods.enabled }}
{{- if .Values.ha.indexer.elasticsearchSecret }}{{ fail "ha.indexer.searchPods and ha.indexer.elasticsearchSecret can't both be set" }}{{ end }}
{{- if lt (int .Values.ha.indexer.searchPods.replicas) 1 }}{{ fail "ha.indexer.searchPods.replicas must be at least 1" }}{{ end }}
{{- if not (has (int .Values.ha.indexer.searchPods.sets) (list 1 2)) }}{{ fail "ha.indexer.searchPods.sets must be 1 or 2" }}{{ end }}
{{- end }}
{{- else if .Values.ha.indexer.searchPods.enabled }}
{{- fail "ha.indexer.searchPods needs ha.enabled" }}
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

{{/* Environment of an instance (dict: Values, Chart, Release and searchPod, true for a search pod). */}}
{{- define "gitdepo.env" -}}
- {name: GITEA__SERVER__ROOT_URL, value: {{ .Values.rootUrl | quote }}}
{{- with .Values.sshDomain }}
- {name: GITEA__SERVER__SSH_DOMAIN, value: {{ . | quote }}}
{{- end }}
- {name: GITEA__SERVER__SSH_PORT, value: {{ .Values.sshPort | quote }}}
- {name: GITEA__SERVER__SSH_LISTEN_PORT, value: "2222"}
# the server makes the socket's folder private (chmod 0700), which fails on the root-owned emptyDir
# mounted at /run/forgejo: let it create a folder of its own there
- {name: GITEA__SERVER__INTERNAL_LISTENER_PATH, value: "/run/forgejo/private/internal.sock"}
- {name: GITEA__DATABASE__DB_TYPE, value: {{ .Values.database.type | quote }}}
{{- if .Values.pgbouncer.enabled }}
# through PgBouncer (pgbouncer.*), which connects to {{ .Values.database.host }}
- {name: GITEA__DATABASE__HOST, value: "{{ include "gitdepo.pgbouncerName" . }}.{{ .Release.Namespace }}.svc:6432"}
{{- else }}
- {name: GITEA__DATABASE__HOST, value: {{ .Values.database.host | quote }}}
{{- end }}
- {name: GITEA__DATABASE__NAME, value: {{ include "gitdepo.databaseName" . | quote }}}
- {name: GITEA__DATABASE__USER, value: {{ .Values.database.user | quote }}}
- {name: GITEA__DATABASE__SSL_MODE, value: {{ include "gitdepo.databaseSslMode" . | quote }}}
- name: GITEA__DATABASE__PASSWD
  valueFrom:
    secretKeyRef:
      name: {{ .Values.database.existingSecret }}
      key: {{ .Values.database.secretKey }}
{{- if .Values.ha.enabled }}
{{- include "gitdepo.haEnv" . | nindent 0 }}
{{- end }}
{{- if and .Values.gitPods.enabled (not .searchPod) }}
{{- include "gitdepo.gitPodsEnv" . | nindent 0 }}
{{- end }}
{{- range $section, $keys := .Values.config }}
{{- range $key, $value := $keys }}
- name: {{ printf "GITEA__%s__%s" ($section | upper | replace "." "_0X2E_") ($key | upper) }}
  value: {{ $value | toString | quote }}
{{- end }}
{{- end }}
{{- with .Values.extraEnv }}
{{- toYaml . | nindent 0 }}
{{- end }}
{{- end -}}

{{- define "gitdepo.searchName" -}}
{{ include "gitdepo.fullname" . | trunc 56 | trimSuffix "-" }}-search
{{- end -}}

{{/* Not a superset of gitdepo.selector: the Service, PDB and anti-affinity of gitdepo must not select a search pod. */}}
{{- define "gitdepo.searchSelector" -}}
app.kubernetes.io/name: {{ .Chart.Name }}-search
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/* The index sets: blue, and green with ha.indexer.searchPods.sets: 2 (docs/code-search.md). */}}
{{- define "gitdepo.searchSets" -}}
{{- if eq (int .Values.ha.indexer.searchPods.sets) 2 }}blue green{{ else }}blue{{ end -}}
{{- end -}}

{{/* A set's StatefulSet and Service (dict: root, set): blue keeps the name of a single set. */}}
{{- define "gitdepo.searchSetName" -}}
{{- include "gitdepo.searchName" .root }}{{ if ne .set "blue" }}-{{ .set }}{{ end -}}
{{- end -}}

{{- define "gitdepo.searchSetSelector" -}}
{{ include "gitdepo.searchSelector" .root }}
gitdepo.io/index-set: {{ .set }}
{{- end -}}

{{/* REPO_INDEXER_SEARCH_PODS(_GREEN) (dict: root, set): each search pod of a set by its stable name, in ordinal
order (a pod holds the repositories whose ID modulo the number of pods is its ordinal). */}}
{{- define "gitdepo.searchPodURLs" -}}
{{- $name := include "gitdepo.searchSetName" . -}}
{{- $urls := list -}}
{{- range $i := until (int .root.Values.ha.indexer.searchPods.replicas) -}}
{{- $urls = append $urls (printf "http://%s-%d.%s.%s.svc:3000" $name $i $name $.root.Release.Namespace) -}}
{{- end -}}
{{- join "," $urls -}}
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
{{- with .Values.ha.redis.globalLockSecret }}
- name: GITDEPO_LOCK_REDIS_URL
  valueFrom: {secretKeyRef: {name: {{ . }}, key: url}}
- {name: GITEA__GLOBAL_LOCK__SERVICE_CONN_STR, value: "$(GITDEPO_LOCK_REDIS_URL)/0"}
{{- else }}
- {name: GITEA__GLOBAL_LOCK__SERVICE_CONN_STR, value: "$(GITDEPO_REDIS_URL)/0"}
{{- end }}
- {name: GITEA__QUEUE__TYPE, value: redis}
- {name: GITEA__QUEUE__CONN_STR, value: "$(GITDEPO_REDIS_URL)/1"}
- {name: GITEA__CACHE__ADAPTER, value: redis}
- {name: GITEA__CACHE__HOST, value: "$(GITDEPO_REDIS_URL)/2"}
- {name: GITEA__SESSION__PROVIDER, value: redis}
- {name: GITEA__SESSION__PROVIDER_CONFIG, value: "$(GITDEPO_REDIS_URL)/3"}
- {name: GITEA__INDEXER__ISSUE_INDEXER_TYPE, value: db}
{{- if .Values.ha.indexer.searchPods.enabled }}
- {name: GITEA__INDEXER__REPO_INDEXER_ENABLED, value: "true"}
- {name: GITEA__INDEXER__REPO_INDEXER_TYPE, value: zoekt}
{{- if .searchPod }}
- {name: GITEA__INDEXER__REPO_INDEXER_SEARCH_POD, value: "true"}
- {name: GITEA__INDEXER__REPO_INDEXER_PATH, value: /var/lib/gitdepo-index/zoekt}
# the repositories are read through the instances' content port, from their volume
- {name: GITEA__INDEXER__REPO_INDEXER_CONTENT_URL, value: "http://{{ include "gitdepo.fullname" . }}-content.{{ .Release.Namespace }}.svc:3001"}
{{- else }}
- {name: GITEA__INDEXER__REPO_INDEXER_SEARCH_PODS, value: {{ include "gitdepo.searchPodURLs" (dict "root" . "set" "blue") | quote }}}
{{- if eq (int .Values.ha.indexer.searchPods.sets) 2 }}
- {name: GITEA__INDEXER__REPO_INDEXER_SEARCH_PODS_GREEN, value: {{ include "gitdepo.searchPodURLs" (dict "root" . "set" "green") | quote }}}
{{- end }}
{{- end }}
{{- else if .Values.ha.indexer.elasticsearchSecret }}
{{- with .Values.ha.indexer.elasticsearchSecret }}
- {name: GITEA__INDEXER__REPO_INDEXER_ENABLED, value: "true"}
- {name: GITEA__INDEXER__REPO_INDEXER_TYPE, value: elasticsearch}
- name: GITEA__INDEXER__REPO_INDEXER_CONN_STR
  valueFrom: {secretKeyRef: {name: {{ . }}, key: url}}
{{- end }}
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
{{- if not .Values.gitPods.shareKinds }}{{ fail "gitPods.shareKinds must name at least one of project, org_direct, personal" }}{{ end }}
{{- range .Values.gitPods.shareKinds }}{{ if not (has . (list "project" "org_direct" "personal")) }}{{ fail (printf "gitPods.shareKinds: unknown kind %q (project, org_direct, personal)" .) }}{{ end }}{{ end }}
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
- {name: GITEA__GIT_PODS__SHARE_KINDS, value: {{ join "," .Values.gitPods.shareKinds | quote }}}
- {name: GITEA__GIT_PODS__IDLE_TIMEOUT, value: {{ .Values.gitPods.idleTimeout | quote }}}
- {name: GITEA__GIT_PODS__PERSONAL_IDLE_TIMEOUT, value: {{ .Values.gitPods.personalIdleTimeout | quote }}}
- {name: GITEA__GIT_PODS__WAKE_TIMEOUT, value: {{ .Values.gitPods.wakeTimeout | quote }}}
- {name: GITEA__GIT_PODS__MIN_REPLICAS, value: {{ .Values.gitPods.minReplicas | quote }}}
- {name: GITEA__GIT_PODS__AUTOSCALE_MAX_REPLICAS, value: {{ .Values.gitPods.autoscale.maxReplicas | quote }}}
- {name: GITEA__GIT_PODS__AUTOSCALE_CPU_PERCENT, value: {{ .Values.gitPods.autoscale.cpuPercent | quote }}}
- {name: GITEA__GIT_PODS__MAIN_URL, value: "http://{{ include "gitdepo.fullname" . }}-http.{{ .Release.Namespace }}.svc:{{ .Values.service.http.port }}/"}
- name: GITEA__GIT_PODS__TOKEN_KEY
  valueFrom: {secretKeyRef: {name: {{ .Values.gitPods.existingSecret }}, key: TOKEN_KEY}}
{{- end -}}

{{- define "gitdepo.pgbouncerName" -}}
{{ include "gitdepo.fullname" . | trunc 53 | trimSuffix "-" }}-pgbouncer
{{- end -}}

{{/* Not a superset of gitdepo.selector: the Service, PDB and anti-affinity of gitdepo must not select PgBouncer. */}}
{{- define "gitdepo.pgbouncerSelector" -}}
app.kubernetes.io/name: {{ .Chart.Name }}-pgbouncer
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/* sslmode of the instances: to PgBouncer verify-full with pgbouncer.tlsSecret, else disable (only with
pgbouncer.allowPlaintextClients); PgBouncer itself connects to the server with database.sslMode. */}}
{{- define "gitdepo.databaseSslMode" -}}
{{- if not .Values.pgbouncer.enabled }}{{ .Values.database.sslMode }}{{ else if .Values.pgbouncer.tlsSecret }}verify-full{{ else }}disable{{ end }}
{{- end -}}

{{/* The CA of pgbouncer.tlsSecret in the instances and search pods, for sslmode=verify-full. */}}
{{- define "gitdepo.pgbouncerCaDir" -}}/etc/gitdepo-pgbouncer-ca{{- end -}}

{{/* database.name, with the CA file of PgBouncer's certificate as sslrootcert (pgx reads it from the URL). */}}
{{- define "gitdepo.databaseName" -}}
{{- $name := .Values.database.name }}
{{- if and .Values.pgbouncer.enabled .Values.pgbouncer.tlsSecret }}
{{- $name = printf "%s%ssslrootcert=%s/ca.crt" $name (ternary "&" "?" (contains "?" $name)) (include "gitdepo.pgbouncerCaDir" .) }}
{{- end }}
{{- $name }}
{{- end -}}

{{- define "gitdepo.validatePgbouncer" -}}
{{- with .Values.pgbouncer }}{{ if .enabled }}
{{- if ne $.Values.database.type "postgres" }}{{ fail "pgbouncer.enabled needs database.type postgres" }}{{ end }}
{{- if not (has .poolMode (list "transaction" "session")) }}{{ fail "pgbouncer.poolMode must be transaction or session" }}{{ end }}
{{- if not (or .tlsSecret .allowPlaintextClients) }}{{ fail "pgbouncer.enabled needs pgbouncer.tlsSecret (TLS from the instances), or pgbouncer.allowPlaintextClients: true to send queries unencrypted on the pod network" }}{{ end }}
{{- $pg := . }}
{{- range $section, $keys := $.Values.config }}{{ if eq (lower $section) "database" }}{{ range $key, $_ := $keys }}
{{- if and (eq (upper $key) "SCHEMA") (eq $pg.poolMode "transaction") }}{{ fail "pgbouncer.poolMode transaction can't be used with config.database.SCHEMA (search_path is set per connection): use session" }}{{ end }}
{{- if has (upper $key) (list "HOST" "SSL_MODE" "NAME") }}{{ fail (printf "pgbouncer.enabled sets the instances' database %s itself: remove config.database.%s (database.host and database.sslMode are the server's; database.name names the database on both the server and PgBouncer)" (upper $key) $key) }}{{ end }}
{{- end }}{{ end }}{{ end }}
{{- if contains "," $.Values.database.host }}{{ fail "pgbouncer.enabled needs a single database.host" }}{{ end }}
{{- if contains "/" $.Values.database.host }}{{ fail "pgbouncer.enabled needs database.host as host:port, not a socket" }}{{ end }}
{{- if and (contains ":" (regexReplaceAll ":[0-9]+$" $.Values.database.host "")) (not (hasPrefix "[" $.Values.database.host)) }}{{ fail "pgbouncer.enabled needs an IPv6 database.host in brackets: [fd00::1]:5432" }}{{ end }}
{{- if lt (int .replicas) 1 }}{{ fail "pgbouncer.replicas must be at least 1" }}{{ end }}
{{- end }}{{ end }}
{{- end -}}
