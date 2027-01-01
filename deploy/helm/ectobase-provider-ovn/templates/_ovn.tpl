{{/* The host and the port of `server`. */}}
{{- define "ovn.server" -}}
{{- $s := required "server is required: the URL at which the hosts reach the provider's API server" .Values.server -}}
{{- if not (regexMatch "^https://[^/]+$" $s) }}{{ fail (printf "server: %q is not of the form https://<host>[:<port>]" $s) }}{{ end -}}
{{- $s -}}
{{- end -}}

{{/* A certificate of the Issuer for providers, in the Secret of its name: (list $ "<component>" "<suffix>" <spec>). */}}
{{- define "ovn.certificate" -}}
{{- $root := index . 0 -}}
{{- $name := printf "%s-%s" $root.Release.Name (index . 2) -}}
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: {{ $name }}
  namespace: ectobase-providers
  labels:
    {{- include "ectobase.labels" (list $root (index . 1)) | nindent 4 }}
spec:
  secretName: {{ $name }}
  {{- toYaml (index . 3) | nindent 2 }}
  {{- include "ovn.keys" $root | nindent 2 }}
  issuerRef:
    kind: Issuer
    name: ectobase-provider-ca
{{- end -}}

{{/* How long a certificate is valid, and its key. */}}
{{- define "ovn.keys" -}}
duration: 2160h
privateKey:
  algorithm: ECDSA
  size: 256
  rotationPolicy: Always
revisionHistoryLimit: 2
{{- end -}}

{{/* Pod fields that keep a program from everything it does not need. */}}
{{- define "ovn.podSecurity" -}}
securityContext:
  runAsNonRoot: true
  runAsUser: 65532
  runAsGroup: 65532
  fsGroup: 65532
  seccompProfile:
    type: RuntimeDefault
{{- end -}}
{{- define "ovn.containerSecurity" -}}
securityContext:
  allowPrivilegeEscalation: false
  readOnlyRootFilesystem: true
  capabilities:
    drop: [ALL]
{{- end -}}

{{/* nodeSelector and tolerations of a component's values. */}}
{{- define "ovn.where" -}}
{{- with .nodeSelector }}
nodeSelector:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .tolerations }}
tolerations:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- end -}}

{{/* The Secret with the API server's certificate for etcd, or "" for an etcd without TLS. */}}
{{- define "ovn.etcdSecret" -}}
{{- if .Values.apiserver.etcdServers }}{{ .Values.apiserver.etcdSecret }}{{ else }}{{ .Release.Name }}-etcd-client{{ end -}}
{{- end -}}

{{/* The flags for etcd, the same of the API server and of `restored`. */}}
{{- define "ovn.etcdFlags" -}}
- --etcd-servers={{ .Values.apiserver.etcdServers | default (list (printf "https://%s-etcd-0.%s-etcd.ectobase-providers.svc:2379" .Release.Name .Release.Name)) | join "," }}
{{- if include "ovn.etcdSecret" . }}
- --etcd-cafile=/etc/ectobase/etcd/ca.crt
- --etcd-certfile=/etc/ectobase/etcd/tls.crt
- --etcd-keyfile=/etc/ectobase/etcd/tls.key
{{- end }}
{{- end -}}

{{/* The init container that loads kernel modules which are not in /sys/module yet: (list $ <modules> <whether the pod needs them>). */}}
{{- define "ovn.loadModules" -}}
{{- $root := index . 0 -}}
{{- $v := $root.Values.node -}}
- name: modules
  image: {{ include "ectobase.image" (list $root $v.openvswitchImage) }}
  imagePullPolicy: {{ $root.Values.image.pullPolicy }}
  command:
    - /opt/ectobase/bin/sh
    - {{ ternary "-euc" "-uc" (index . 2) }}
    - for m; do [ -d "/sys/module/$m" ] || /opt/ectobase/bin/modprobe "$m"; done{{ if not (index . 2) }}; true{{ end }}
    - modules
    {{- toYaml (index . 1) | nindent 4 }}
  resources:
    {{- toYaml $v.databaseResources | nindent 4 }}
  securityContext:
    privileged: true
  volumeMounts:
    - name: modules
      mountPath: /lib/modules
      readOnly: true
    {{- if $v.hostNixStore }}
    - name: nix-store
      mountPath: /nix/store
      readOnly: true
    {{- end }}
{{- end -}}

{{/* Its volumes. */}}
{{- define "ovn.moduleVolumes" -}}
- name: modules
  hostPath:
    path: {{ .Values.node.modulesPath }}
    type: Directory
{{- if .Values.node.hostNixStore }}
- name: nix-store
  hostPath:
    path: /nix/store
    type: Directory
{{- end }}
{{- end -}}
