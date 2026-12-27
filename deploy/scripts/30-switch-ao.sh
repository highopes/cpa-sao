#!/usr/bin/env bash
# Show or change how CPA works with Splunk AO:
#
#   bash deploy/scripts/30-switch-ao.sh status
#   bash deploy/scripts/30-switch-ao.sh off        # plain CPA, the plugin is not loaded
#   bash deploy/scripts/30-switch-ao.sh observe    # traces only
#   bash deploy/scripts/30-switch-ao.sh control    # traces, and Agent Control can block
#
# The choice is saved as CPA_AO_MODE in cpa.conf. A change replaces the Pod (about 20 s);
# running requests can finish, traces of unfinished turns are sent first.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
TARGET="${1:-status}"
[[ "$TARGET" =~ ^(status|off|observe|control)$ && $# -le 1 ]] || die "usage: $0 status|off|observe|control"
load_settings

if [[ "$TARGET" != status ]]; then
  start_log switch-ao
  before="$CPA_AO_MODE"
  save() {
    if grep -q '^CPA_AO_MODE=' "$CONFIG_FILE"; then
      sed -i "s/^CPA_AO_MODE=.*/CPA_AO_MODE=\"$1\"/" "$CONFIG_FILE"
    else
      printf 'CPA_AO_MODE="%s"\n' "$1" >> "$CONFIG_FILE"
    fi
  }
  save "$TARGET"
  if ! python3 "$CONF_TOOL" check "$CONFIG_FILE"; then
    save "$before"
    die "nothing was changed"
  fi
  CPA_AO_MODE="$TARGET"
  write_config_secret
  if [[ "$TARGET" != off ]]; then write_plugin_secret; fi
  deploy_release 1
  wait_for_ingress
fi

log "cpa.conf:    $CPA_AO_MODE"
if kc get "deployment/$RELEASE" -o jsonpath='{.spec.template.spec.initContainers[*].name}' | grep -qw plugin; then
  log "running Pod: with the plugin"
  kc logs "deployment/$RELEASE" -c cpa --tail=-1 | grep -oE 'splunk-ao: (client .*|configuration rejected.*)' | sort -u | sed 's/^/  /'
else
  log "running Pod: plain CPA, without the plugin"
fi
