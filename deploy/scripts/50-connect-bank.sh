#!/usr/bin/env bash
# Route the model traffic of multi-agent-bank (highopes/galileo-demo, deploy/imlab)
# through CPA, or back to the upstream. Run it on the node that holds both working copies.
#
#   bash deploy/scripts/50-connect-bank.sh BANK_DIR status
#   bash deploy/scripts/50-connect-bank.sh BANK_DIR gateway [--headers]
#   bash deploy/scripts/50-connect-bank.sh BANK_DIR upstream
#
# --headers also turns on the session and agent request headers (needs an application
# image with APP_MODEL_GATEWAY_HEADERS). URL and key come from cpa.conf, so the bank
# configuration holds the upstream key only while it is connected to the upstream.
# Switching replaces the Pod: open chats are lost.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
usage() { die "usage: $0 BANK_DIR status | gateway [--headers] | upstream"; }
[[ $# -ge 2 && $# -le 3 && -f "$1/deploy/imlab/20-deploy.sh" ]] || usage
BANK_DIR="$(cd "$1" && pwd)"; ACTION="$2"; HEADERS=false
[[ "${3:-}" == "" ]] || { [[ "$ACTION" == gateway && "$3" == --headers ]] && HEADERS=true || usage; }
[[ "$ACTION" =~ ^(status|gateway|upstream)$ ]] || usage
BANK_CONF="$BANK_DIR/kup.conf.imlab"
[[ -f "$BANK_CONF" ]] || die "file not found: $BANK_CONF"
[[ "$ACTION" == status ]] || start_log "connect-bank-$ACTION"
load_settings

bank_settings() { # status | gateway | upstream; prints no key
  python3 - "$CONFIG_FILE" "$BANK_CONF" "$1" "$HEADERS" "$CPA_PORT" "$(dirname "$CONF_TOOL")" <<'PY'
import os, re, sys, tempfile
from pathlib import Path

cpa_path, bank_path, action, headers, port, tools = sys.argv[1:7]
sys.dont_write_bytecode = True
sys.path.insert(0, tools)
import cpa_conf

conf, bank = cpa_conf.load(cpa_path), Path(bank_path)
lines = bank.read_text(encoding="utf-8").splitlines(keepends=True)
URL, KEY, FLAG = "GALILEO_APP_MODEL_BASE_URL", "GALILEO_APP_MODEL_API_KEY", "IMLAB_MODEL_GATEWAY_HEADERS"
routes = {
    "gateway": (f"http://{conf['CPA_NAMESPACE']}.{conf['CPA_NAMESPACE']}.svc.cluster.local:{port}/v1",
                conf[cpa_conf.client_variable("multi-agent-bank")]),
    "upstream": (conf["CPA_UPSTREAM_BASE_URL"], conf["CPA_UPSTREAM_API_KEY"]),
}


def position(name):
    hits = [i for i, line in enumerate(lines) if line.split("=", 1)[0] == name]
    if len(hits) > 1:
        raise SystemExit(f"{bank.name}: {name} is set more than once")
    return hits[0] if hits else None


def get(name):
    at = position(name)
    return "" if at is None else re.sub(r'^"|"$', "", lines[at].split("=", 1)[1].strip())


def put(name, value):
    at = position(name)
    if at is None:
        lines.append(f'{name}="{value}"\n')
    else:
        lines[at] = f'{name}="{value}"\n'


if action != "status":
    url, key = routes[action]
    put(URL, url)
    put(KEY, key)
    put(FLAG, headers)
    with tempfile.NamedTemporaryFile("w", encoding="utf-8", dir=bank.parent, prefix="kup.conf.imlab.", delete=False) as handle:
        handle.writelines(lines)
    os.chmod(handle.name, 0o600)
    os.replace(handle.name, bank)
route = next((name for name, pair in routes.items() if (get(URL).rstrip("/"), get(KEY)) == (pair[0].rstrip("/"), pair[1])),
             "unknown (URL and key match neither the gateway nor the upstream)")
print(f"configured route: {route}; headers: {get(FLAG) or 'false'}; AO instrumentation: {get('IMLAB_AO_INSTRUMENTATION')}")
PY
}

if [[ "$ACTION" != status ]]; then
  log "$(bank_settings "$ACTION")"
  bash "$BANK_DIR/deploy/imlab/10-prepare-namespace.sh"
  bash "$BANK_DIR/deploy/imlab/20-deploy.sh"
fi
log "$(bank_settings status)"
log "running Pod: $(kubectl -n "$(sed -n 's/^IMLAB_NAMESPACE="\{0,1\}\([a-z0-9-]*\)"\{0,1\}$/\1/p' "$BANK_CONF")" get pods \
  -o jsonpath='{.items[*].status.phase}' 2>/dev/null || echo unknown)"
[[ "$ACTION" == status ]] || log "next: cd $BANK_DIR && bash deploy/imlab/40-verify.sh --chat"
