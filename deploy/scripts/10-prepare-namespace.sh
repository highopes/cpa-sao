#!/usr/bin/env bash
# Prepare the namespace (idempotent): namespace, TLS certificate, CPA configuration, and the
# AO key and CA for the plugin. Writes only to CPA_NAMESPACE. Run it again, followed by
# 20-deploy.sh, after changing cpa.conf or deploy/splunk-ao.yaml.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
start_log prepare-namespace
load_settings

log "namespace $NS"
kubectl create namespace "$NS" --dry-run=client -o yaml | apply_stdin
kubectl label namespace "$NS" app.kubernetes.io/part-of=cpa-sao --overwrite >/dev/null

current_cert() { kc get secret "$RELEASE-tls" -o jsonpath='{.data.tls\.crt}' 2>/dev/null | base64 -d; }
if current_cert | openssl x509 -noout -checkhost "$CPA_HOST" 2>/dev/null | grep -q 'does match'; then
  log "TLS secret $RELEASE-tls (reused)"
else
  log "TLS secret $RELEASE-tls: new self-signed certificate, 3 years"
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  # The host name can be longer than the 64 characters allowed in a CN.
  openssl req -x509 -newkey rsa:2048 -nodes -days 1095 -subj "/CN=cpa-gateway" \
    -addext "subjectAltName=DNS:$CPA_HOST" -keyout "$tmp/tls.key" -out "$tmp/tls.crt" 2>/dev/null
  kc create secret tls "$RELEASE-tls" --cert="$tmp/tls.crt" --key="$tmp/tls.key" --dry-run=client -o yaml | apply_stdin
fi
mkdir -p "$ROOT/.work"
current_cert > "$ROOT/.work/cpa-ca.crt"
openssl x509 -in "$ROOT/.work/cpa-ca.crt" -noout -enddate -ext subjectAltName | sed 's/^/  /'

write_config_secret
if [[ -n "${CPA_PLUGIN_IMAGE_REF:-}" ]]; then write_plugin_secret; fi
kc get secret,configmap -o custom-columns=KIND:.kind,NAME:.metadata.name --no-headers \
  | grep -vE 'kube-root-ca.crt|sh\.helm\.release' | sed 's/^/  /'
log "done; clients outside the cluster must trust .work/cpa-ca.crt (public certificate, no key)"
