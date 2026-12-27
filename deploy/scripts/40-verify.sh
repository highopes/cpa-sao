#!/usr/bin/env bash
# Verify the gateway: Pod, authentication, both clients, streaming, tool calls, and that
# the management API is reachable through port-forward only. Calls the models.
#
#   bash deploy/scripts/40-verify.sh                    # gateway checks
#   bash deploy/scripts/40-verify.sh --compare-direct   # also compare with the upstream itself
#   bash deploy/scripts/40-verify.sh --controls [NAME,NAME...]
#        only check that Splunk AO really blocks: these Controls of docs/ao-setup.md are set to
#        Deny (default: all but cpa-output-pii), and harmless requests pass
set -euo pipefail
source "$(dirname "$0")/lib.sh"
COMPARE=0
CONTROLS=""
case "${1:-}" in
  "") ;;
  --compare-direct) COMPARE=1 ;;
  --controls) CONTROLS="${2:-cpa-prompt-injection,cpa-dangerous-command,cpa-model-access}" ;;
  *) die "usage: $0 [--compare-direct | --controls [NAME,NAME...]]" ;;
esac
start_log verify
load_settings
fail=0
pass() { log "PASS  $*"; }
bad()  { log "FAIL  $*"; fail=1; }
finish() { if [[ $fail == 0 ]]; then log "ALL PASS"; else log "SOME CHECKS FAILED"; exit 1; fi; }

if [[ -n "$CONTROLS" ]]; then
  gateway_target
  python3 "$CHECK_TOOL" "$CONFIG_FILE" --service "$SERVICE_IP:$CPA_PORT" --controls "$CONTROLS" || fail=1
  finish
  exit 0
fi

if kc rollout status "deployment/$RELEASE" --timeout=60s >/dev/null 2>&1; then pass "Deployment ready"; else bad "Deployment not ready"; fi
[[ "$(kc get deployment "$RELEASE" -o jsonpath='{.spec.template.spec.containers[0].image}')" == "$CPA_IMAGE_REF" ]] \
  && pass "image matches cpa.conf" || bad "running image differs from cpa.conf"
[[ "$(kc get deployment "$RELEASE" -o jsonpath='{.spec.template.metadata.annotations.cpa/config-version}')" \
   == "$(kc get secret "$RELEASE-config" -o jsonpath='{.metadata.resourceVersion}')" ]] \
  && pass "the Pod uses the current configuration" || bad "the configuration changed after the last deployment; run 20-deploy.sh"

gateway_target
python3 "$CHECK_TOOL" "$CONFIG_FILE" --service "$SERVICE_IP:$CPA_PORT" --ingress "$NODE_IP:$NODE_PORT" \
  --ca "$ROOT/.work/cpa-ca.crt" || fail=1

# The management API through port-forward. The answer contains keys: check the status only.
kc port-forward "deployment/$RELEASE" 18317:"$CPA_PORT" >/dev/null 2>&1 &
forward=$!
trap 'kill "$forward" 2>/dev/null || true' EXIT
for _ in $(seq 1 20); do curl -s -o /dev/null http://127.0.0.1:18317/healthz && break; sleep 0.5; done
plugins="$(printf 'header = "Authorization: Bearer %s"\n' "$CPA_MANAGEMENT_KEY" \
  | curl -s -w '\n%{http_code}' -K - http://127.0.0.1:18317/v0/management/plugins || true)"
[[ "${plugins##*$'\n'}" == 200 ]] && pass "management API through port-forward -> 200" || bad "management API through port-forward -> ${plugins##*$'\n'}"
if [[ -n "${CPA_PLUGIN_IMAGE_REF:-}" ]]; then
  # CPA goes on without a plugin that it cannot load, and then nothing is observed or controlled.
  version="$(sed '$d' <<<"$plugins" | jq -r '.plugins[]? | select(.id == "splunk-ao" and .registered and .effective_enabled) | .metadata.version // "unknown"' 2>/dev/null || true)"
  [[ -n "$version" ]] && pass "plugin splunk-ao $version is active" || bad "plugin splunk-ao is not active: kubectl -n $NS logs deployment/$RELEASE | grep splunk-ao"
fi
kill "$forward" 2>/dev/null || true

if [[ $COMPARE == 1 ]]; then
  log "the same requests to the upstream directly and through the gateway"
  python3 "$CHECK_TOOL" "$CONFIG_FILE" --service "$SERVICE_IP:$CPA_PORT" --compare-direct || fail=1
fi
finish
