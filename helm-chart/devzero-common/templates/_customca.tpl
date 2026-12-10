{{/*
A private certificate authority for the component's connection to dakr, set
once by the platform umbrella for every component:

  global.customCA.configMapName  a ConfigMap in the release namespace, or
  global.customCA.secretName     a Secret in the release namespace
  global.customCA.key            the key holding the PEM bundle (ca.crt)

The bundle is mounted at /etc/devzero/custom-ca/ca.crt and SSL_CERT_DIR names
that directory after /etc/ssl/certs. Go reads SSL_CERT_DIR in addition to the
image's CA file, so the public roots stay trusted, and it needs no
update-ca-certificates, which distroless and scratch images do not have. Go
reads the roots once at startup: a pod trusts a rotated bundle after it
restarts. Nothing is rendered when neither name is set, and the component
keeps the image's own roots.

Each helper takes the chart's root context and renders list items, or
nothing, for the container's env and volumeMounts and the pod's volumes:

  env:
    - name: FOO
      value: bar
    {{- with include "devzero-common.customCA.env" . }}{{ . | nindent 4 }}{{- end }}
*/}}
{{- define "devzero-common.customCA.dir" -}}/etc/devzero/custom-ca{{- end -}}

{{/*
"configMap", "secret", or "" when no custom CA is set. Fails the render when
both names are set.
*/}}
{{- define "devzero-common.customCA.source" -}}
{{- $ca := (.Values.global | default dict).customCA | default dict -}}
{{- $cm := $ca.configMapName | default "" | toString -}}
{{- $sec := $ca.secretName | default "" | toString -}}
{{- if and $cm $sec -}}
{{- fail "global.customCA: set configMapName or secretName, not both" -}}
{{- else if $cm -}}configMap
{{- else if $sec -}}secret
{{- end -}}
{{- end -}}

{{- define "devzero-common.customCA.env" -}}
{{- if include "devzero-common.customCA.source" . -}}
- name: SSL_CERT_DIR
  value: "/etc/ssl/certs:{{ include "devzero-common.customCA.dir" . }}"
{{- end -}}
{{- end -}}

{{- define "devzero-common.customCA.volumeMount" -}}
{{- if include "devzero-common.customCA.source" . -}}
- name: devzero-custom-ca
  mountPath: {{ include "devzero-common.customCA.dir" . }}
  readOnly: true
{{- end -}}
{{- end -}}

{{- define "devzero-common.customCA.volume" -}}
{{- $source := include "devzero-common.customCA.source" . -}}
{{- if $source -}}
{{- $ca := .Values.global.customCA -}}
{{- $items := list (dict "key" ($ca.key | default "ca.crt" | toString) "path" "ca.crt") -}}
- name: devzero-custom-ca
  {{- if eq $source "configMap" }}
  configMap:
    name: {{ $ca.configMapName | toString | quote }}
    items: {{- toYaml $items | nindent 6 }}
  {{- else }}
  secret:
    secretName: {{ $ca.secretName | toString | quote }}
    items: {{- toYaml $items | nindent 6 }}
  {{- end }}
{{- end -}}
{{- end -}}
