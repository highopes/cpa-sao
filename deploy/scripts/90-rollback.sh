#!/usr/bin/env bash
# Roll the release back. The image and chart return to the chosen revision; the Secrets
# (CPA configuration, certificate) keep their current content.
#
#   bash deploy/scripts/90-rollback.sh              # previous revision
#   bash deploy/scripts/90-rollback.sh <revision>
set -euo pipefail
source "$(dirname "$0")/lib.sh"
start_log rollback
load_settings
helm -n "$NS" history "$RELEASE" --max 10
current="$(helm -n "$NS" history "$RELEASE" -o json | jq -r '[.[] | select(.status == "deployed")][-1].revision')"
target="${1:-$((current - 1))}"
[[ "$target" =~ ^[1-9][0-9]*$ && "$target" != "$current" ]] || die "usage: $0 [revision other than $current]"
helm -n "$NS" rollback "$RELEASE" "$target" --wait --timeout 5m
wait_for_ingress
if [[ "$(helm -n "$NS" get values "$RELEASE" -o json | jq -r '.image.repository + "@" + .image.digest')" != "$CPA_IMAGE_REF" ]]; then
  log "NOTE  the image now differs from CPA_IMAGE_REF in cpa.conf; update it before the next 20-deploy.sh"
fi
helm -n "$NS" history "$RELEASE" --max 3
log "done"
