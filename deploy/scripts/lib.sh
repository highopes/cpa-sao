# shellcheck shell=bash
# Shared helpers. Run the numbered scripts with "bash <script>"; do not source them into
# an interactive shell (they use set -euo pipefail).
#
# All settings come from one private file, cpa.conf. Secret values only travel through
# pipes: never into Helm values, command-line arguments or logs.

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CONFIG_FILE="${CPA_CONFIG:-$ROOT/cpa.conf}"
CHART_DIR="$ROOT/deploy/helm/cpa"
LOG_DIR="$ROOT/.work/logs"
CONF_TOOL="$ROOT/deploy/scripts/cpa_conf.py"
CHECK_TOOL="$ROOT/deploy/scripts/check_gateway.py"
CPA_PORT=8317

log()  { printf '%s %s\n' "$(date '+%H:%M:%S')" "$*"; }
die()  { log "ERROR: $*" >&2; exit 1; }
need() { command -v "$1" >/dev/null 2>&1 || die "missing required command: $1"; }

start_log() {
  mkdir -p "$LOG_DIR"
  chmod 700 "$ROOT/.work" "$LOG_DIR"
  LOG_FILE="$LOG_DIR/$1-$(date '+%Y%m%d-%H%M%S').log"
  exec > >(tee -a "$LOG_FILE") 2>&1
  log "log: ${LOG_FILE#"$ROOT"/}"
}

load_settings() {
  local tool
  for tool in kubectl helm jq openssl curl python3; do need "$tool"; done
  [[ -f "$CONFIG_FILE" ]] || die "private config not found: $CONFIG_FILE (run 00-init-config.sh)"
  chmod 600 "$CONFIG_FILE"
  python3 "$CONF_TOOL" check "$CONFIG_FILE" || exit 1
  # Not exported on purpose: child processes must not inherit the secrets.
  # shellcheck disable=SC1090
  source "$CONFIG_FILE"
  NS="$CPA_NAMESPACE"
  RELEASE="$CPA_NAMESPACE"
  CPA_AO_MODE="${CPA_AO_MODE:-off}"
  assert_cluster
}

assert_cluster() {
  local uid
  uid="$(kubectl get namespace kube-system -o jsonpath='{.metadata.uid}')" || die "cannot reach the cluster"
  [[ "$uid" == "$CPA_CLUSTER_UID" ]] \
    || die "the current kubectl context is another cluster (kube-system UID differs); nothing was changed"
}

kc() { kubectl -n "$NS" "$@"; }

# Idempotent create-or-update of an object read from stdin.
apply_stdin() { kubectl apply -f - >/dev/null; }

write_config_secret() {
  log "secret $RELEASE-config"
  python3 "$CONF_TOOL" render "$CONFIG_FILE" \
    | kc create secret generic "$RELEASE-config" --from-file=config.yaml=/dev/stdin --dry-run=client -o yaml \
    | apply_stdin
}

# The AO key and the internal CA of AO, for the plugin. A new key needs no restart: Kubernetes
# updates the mounted file within a minute or two, and the plugin reads it every time.
write_plugin_secret() {
  local ca
  ca="$(kubectl -n galileo get configmap galileo-internal-ca-cert -o jsonpath='{.data.ca\.crt}')"
  [[ "$ca" == *"BEGIN CERTIFICATE"* ]] || die "cannot read the internal CA of Splunk AO"
  log "secret $RELEASE-splunk-ao"
  printf '%s' "$CPA_AO_API_KEY" \
    | kc create secret generic "$RELEASE-splunk-ao" --from-file=api-key=/dev/stdin --from-literal=ca.crt="$ca" \
        --dry-run=client -o yaml \
    | apply_stdin
}

deploy_release() { # REPLICAS
  local plugin=""
  if [[ "$CPA_AO_MODE" != off ]]; then plugin="$CPA_PLUGIN_IMAGE_REF"; fi
  log "helm upgrade --install $RELEASE (replicas $1)"
  jq -n --argjson replicas "$1" --arg image "${CPA_IMAGE_REF%@*}" --arg digest "${CPA_IMAGE_REF#*@}" \
    --arg version "$(kc get secret "$RELEASE-config" -o jsonpath='{.metadata.resourceVersion}')" \
    --arg class "$CPA_INGRESS_CLASS" --arg host "$CPA_HOST" --arg plugin "$plugin" '
    {replicaCount: $replicas, image: {repository: $image, digest: $digest}, configVersion: $version,
     plugin: (($plugin + "@") | split("@") | {repository: .[0], digest: .[1]}),
     ingress: {className: $class, host: $host}}' \
    | helm upgrade --install "$RELEASE" "$CHART_DIR" -n "$NS" -f - --history-max 20 --wait --timeout 5m \
    | grep -E '^(STATUS|REVISION):'
}

# ingress-nginx needs a few seconds to notice a new Pod or certificate. Until then it
# answers 503 or presents the old certificate, although the release is ready.
wait_for_ingress() {
  local code="" i
  gateway_target
  for i in $(seq 1 60); do
    code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 5 --cacert "$ROOT/.work/cpa-ca.crt" \
      --resolve "$CPA_HOST:$NODE_PORT:$NODE_IP" "https://$CPA_HOST:$NODE_PORT/v1/models" || true)"
    [[ "$code" == 401 ]] && { log "ingress ready after $((i - 1)) s"; return 0; }
    sleep 1
  done
  die "ingress answers $code without a key (expected 401)"
}

# Addresses used by the checks. Nodes do not resolve *.svc.cluster.local.
gateway_target() {
  SERVICE_IP="$(kc get service "$RELEASE" -o jsonpath='{.spec.clusterIP}')"
  NODE_PORT="$(kubectl -n "${CPA_INGRESS_SERVICE%%/*}" get service "${CPA_INGRESS_SERVICE#*/}" \
    -o jsonpath='{.spec.ports[?(@.name=="https")].nodePort}')"
  NODE_IP="$(kubectl get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')"
}
