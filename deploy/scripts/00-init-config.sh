#!/usr/bin/env bash
# Create cpa.conf from cpa.conf.example: read the cluster UID, generate the client and
# management keys, and import values from other private files (KEY=value or TOML).
#
#   bash deploy/scripts/00-init-config.sh [--import SETTING FILE NAME]...
#
#   --import CPA_UPSTREAM_OPENAI_API_KEY other/secrets.toml openai_api_key
#
# Existing values are kept: run it again after adding a client to CPA_CLIENTS. Nothing
# secret is printed.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
imports=()
while [[ $# -gt 0 ]]; do
  [[ "$1" == --import && $# -ge 4 && "$2" == CPA_* ]] || die "usage: $0 [--import SETTING FILE NAME]..."
  [[ -f "$3" ]] || die "file not found: $3"
  imports+=("$2" "$3" "$4"); shift 4
done
need kubectl; need python3
umask 077
[[ -f "$CONFIG_FILE" ]] || install -m 600 "$ROOT/cpa.conf.example" "$CONFIG_FILE"
uid="$(kubectl get namespace kube-system -o jsonpath='{.metadata.uid}')"
python3 - "$CONFIG_FILE" "$uid" ${imports[@]+"${imports[@]}"} <<'PY'
import os, re, secrets, sys, tempfile, tomllib
from pathlib import Path

path, uid, imports = Path(sys.argv[1]), sys.argv[2], sys.argv[3:]
LINE = re.compile(r'([A-Z][A-Z0-9_]*)=(?:"([^"]*)"|(\S*))\s*')


def read(file):
    if ".toml" in Path(file).suffixes:
        return {k: v for k, v in tomllib.loads(Path(file).read_text(encoding="utf-8")).items() if isinstance(v, str)}
    pairs = (LINE.fullmatch(line) for line in Path(file).read_text(encoding="utf-8").splitlines())
    return {m[1]: m[2] if m[2] is not None else m[3] for m in pairs if m}


conf = read(path)
wanted = {"CPA_CLUSTER_UID": uid, "CPA_MANAGEMENT_KEY": secrets.token_urlsafe(32)}
for setting, file, name in zip(*[iter(imports)] * 3):
    value = read(file).get(name)
    if not value:
        raise SystemExit(f"ERROR: {Path(file).name} has no value for {name}")
    wanted[setting] = value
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
