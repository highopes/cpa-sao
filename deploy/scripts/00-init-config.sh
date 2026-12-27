#!/usr/bin/env bash
# Create cpa.conf from cpa.conf.example: read the cluster UID, generate the client and
# management keys, and import the upstream URL and key from another private file.
#
#   bash deploy/scripts/00-init-config.sh --upstream-from FILE URL_VARIABLE KEY_VARIABLE
#
# Existing values are kept: run it again after adding a client to CPA_CLIENTS. Nothing
# secret is printed.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
[[ "${1:-}" == --upstream-from && $# -eq 4 ]] || die "usage: $0 --upstream-from FILE URL_VARIABLE KEY_VARIABLE"
[[ -f "$2" ]] || die "file not found: $2"
need kubectl; need python3
umask 077
[[ -f "$CONFIG_FILE" ]] || install -m 600 "$ROOT/cpa.conf.example" "$CONFIG_FILE"
uid="$(kubectl get namespace kube-system -o jsonpath='{.metadata.uid}')"
python3 - "$CONFIG_FILE" "$uid" "$2" "$3" "$4" <<'PY'
import os, re, secrets, sys, tempfile
from pathlib import Path

path, uid, source, url_name, key_name = Path(sys.argv[1]), *sys.argv[2:6]
LINE = re.compile(r'([A-Z][A-Z0-9_]*)=(?:"([^"]*)"|(\S*))\s*')


def read(file):
    pairs = (LINE.fullmatch(line) for line in Path(file).read_text(encoding="utf-8").splitlines())
    return {m[1]: m[2] if m[2] is not None else m[3] for m in pairs if m}


conf, upstream = read(path), read(source)
wanted = {"CPA_CLUSTER_UID": uid, "CPA_UPSTREAM_BASE_URL": upstream[url_name], "CPA_UPSTREAM_API_KEY": upstream[key_name],
          "CPA_MANAGEMENT_KEY": secrets.token_urlsafe(32)}
for client in conf["CPA_CLIENTS"].split():
    wanted["CPA_CLIENT_KEY_" + re.sub(r"[^A-Z0-9]", "_", client.upper())] = "cpa-" + secrets.token_urlsafe(32)
new = {key: value for key, value in wanted.items() if conf.get(key, "") in ("", "ReplaceMe")}
lines = path.read_text(encoding="utf-8").splitlines(keepends=True)
for key, value in new.items():
    hits = [i for i, line in enumerate(lines) if line.split("=", 1)[0] == key]
    if hits:
        lines[hits[0]] = f'{key}="{value}"\n'
    else:
        lines.append(f'{key}="{value}"\n')
with tempfile.NamedTemporaryFile("w", encoding="utf-8", dir=path.parent, prefix="cpa.conf.", delete=False) as handle:
    handle.writelines(lines)
os.chmod(handle.name, 0o600)
os.replace(handle.name, path)
print("set: " + (", ".join(new) or "nothing, all values were already present"))
PY
python3 "$CONF_TOOL" check "$CONFIG_FILE"
log "$(basename "$CONFIG_FILE") is complete"
