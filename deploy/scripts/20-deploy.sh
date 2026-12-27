#!/usr/bin/env bash
# Install or upgrade the release with the image and settings from cpa.conf.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
start_log deploy
load_settings
kc get "secret/$RELEASE-tls" "secret/$RELEASE-config" >/dev/null || die "run 10-prepare-namespace.sh first"
deploy_release 1
wait_for_ingress
kc get pods -o wide
log "done; next: bash deploy/scripts/40-verify.sh"
