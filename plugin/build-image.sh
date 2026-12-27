#!/usr/bin/env bash
# Test and build the plugin image for linux/amd64, load it into the official CPA image as a
# smoke test, and publish it. Needs Docker, and "docker login" for --push.
#
#   bash plugin/build-image.sh            # build and smoke test
#   bash plugin/build-image.sh --push     # also publish; prints CPA_PLUGIN_IMAGE_REF
#
# Environment: IMAGE (repository), GOPROXY.
set -euo pipefail
cd "$(dirname "$0")/.."
IMAGE="${IMAGE:-docker.io/highope/cpa-splunk-ao-plugin}"
CPA_IMAGE="$(sed -n 's/^CPA_IMAGE_REF="\(.*\)"$/\1/p' cpa.conf.example)"
[[ -z "$(git status --porcelain -- plugin deploy/splunk-ao.yaml)" ]] \
  || { echo "commit the plugin first: the tag names the commit" >&2; exit 1; }
version="0.1.0-$(git rev-parse --short=7 HEAD)"

docker build --platform linux/amd64 -f plugin/Dockerfile --build-arg VERSION="$version" \
  ${GOPROXY:+--build-arg GOPROXY="$GOPROXY"} -t "$IMAGE:$version" .

work="$(mktemp -d)"
name="cpa-splunk-ao-smoke-$$"
trap 'docker rm -f "$name" >/dev/null 2>&1 || true; rm -rf "$work"' EXIT
mkdir -p "$work/plugins/linux/amd64"
docker create --name "$name" "$IMAGE:$version" >/dev/null
docker cp -q "$name:/plugin/splunk-ao.so" "$work/plugins/linux/amd64/"
docker rm "$name" >/dev/null
echo smoke > "$work/key"
cp plugin/testdata/smoke.yaml "$work/config.yaml"
chmod -R a+rwX "$work"
docker run -d --name "$name" --platform linux/amd64 --read-only --tmpfs /tmp --user 10001:10001 -e HOME=/data \
  -v "$work:/data" -w /data "$CPA_IMAGE" /CLIProxyAPI/CLIProxyAPI --config /data/config.yaml --local-model >/dev/null
for _ in $(seq 1 30); do
  docker logs "$name" 2>&1 | grep -q 'plugin registered' && break
  sleep 1
done
docker logs "$name" 2>&1 | grep 'plugin registered' \
  || { docker logs "$name" 2>&1 | tail -20; echo "SMOKE FAIL" >&2; exit 1; }
docker stop "$name" >/dev/null
docker logs "$name" 2>&1 | grep -q 'splunk-ao: stopped' || { echo "SMOKE FAIL: no clean stop" >&2; exit 1; }
echo "SMOKE PASS $version, $(stat -c %s "$work/plugins/linux/amd64/splunk-ao.so") bytes"

if [[ "${1:-}" == --push ]]; then
  docker push -q "$IMAGE:$version" >/dev/null
  digest="$(docker inspect --format '{{index .RepoDigests 0}}' "$IMAGE:$version")"
  echo "CPA_PLUGIN_IMAGE_REF=\"$IMAGE@${digest#*@}\""
fi
