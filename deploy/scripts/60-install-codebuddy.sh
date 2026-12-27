#!/usr/bin/env bash
# Install CodeBuddy CLI on a host outside the cluster and connect it to CPA. Run as root on
# that host. The client key is read from standard input:
#
#   <print the key> | bash deploy/scripts/60-install-codebuddy.sh --node-ip IP --ca FILE \
#       [--model qwen3.7-flash] [--other-model gpt-6-luna] [--host cpa.imlab.internal] \
#       [--port 31443] [--node /usr/bin/node] [--version 2.192.0]
#   bash deploy/scripts/60-install-codebuddy.sh --uninstall
#
# It uses its own directory (/opt/codebuddy) and an existing Node.js, and does not touch other
# npm packages. An existing ~/.codebuddy/models.json is backed up. Run it again to change a
# setting; --model is used for everything, --other-model is only offered in /model.
set -euo pipefail
HOST=cpa.imlab.internal PORT=31443 VERSION=2.192.0 NODE=/usr/bin/node NODE_IP="" CA=""
PREFIX=/opt/codebuddy CONF=/etc/codebuddy-cpa COMMAND=/usr/local/bin/codebuddy
MODEL=qwen3.7-flash OTHER_MODEL=gpt-6-luna
HOSTS_MARK="# cpa-sao: CPA gateway (ingress NodePort)"
die() { echo "ERROR: $*" >&2; exit 1; }
[[ "$(id -u)" == 0 ]] || die "run as root"

if [[ "${1:-}" == --uninstall ]]; then
  rm -rf "$PREFIX" "$CONF" "$COMMAND"
  sed -i "/^$HOSTS_MARK\$/,+1d" /etc/hosts
  echo "removed $PREFIX, $CONF, $COMMAND and the /etc/hosts entry; ~/.codebuddy (settings and history) was kept"
  exit 0
fi
while [[ $# -gt 0 ]]; do
  [[ $# -ge 2 ]] || die "missing value for $1"
  case "$1" in
    --node-ip) NODE_IP="$2" ;; --ca) CA="$2" ;; --host) HOST="$2" ;; --port) PORT="$2" ;;
    --node) NODE="$2" ;; --model) MODEL="$2" ;; --other-model) OTHER_MODEL="$2" ;; --version) VERSION="$2" ;; *) die "unknown option $1" ;;
  esac
  shift 2
done
[[ "$NODE_IP" =~ ^[0-9.]+$ && -f "$CA" ]] || die "--node-ip and --ca are required"
[[ -x "$NODE" ]] || die "Node.js not found: $NODE"
"$NODE" -e 'const [a,b,c]=process.versions.node.split(".").map(Number);process.exit(a>18||(a===18&&(b>20||(b===20&&c>=8)))?0:1)' \
  || die "CodeBuddy needs Node.js 18.20.8 or newer"
[[ ! -t 0 ]] || die "pipe the client key into this script"
key="$(cat)"; [[ "$key" =~ ^[A-Za-z0-9_-]{20,}$ ]] || die "standard input is not a client key"

echo "== CodeBuddy $VERSION in $PREFIX"
install -d -m 755 "$PREFIX"
PATH="$(dirname "$NODE"):$PATH" "$(dirname "$NODE")/npm" install --prefix "$PREFIX" --no-audit --no-fund --ignore-scripts \
  --loglevel=error "@tencent-ai/codebuddy-code@$VERSION" < /dev/null

echo "== $CONF (key and certificate)"
install -d -m 700 "$CONF"
install -m 600 "$CA" "$CONF/ca.crt"
( umask 077; printf 'CPA_API_KEY=%s\n' "$key" > "$CONF/key.env" ); unset key
# CodeBuddy puts this in front of every shell command it runs. Without it, a plain "env"
# would send the client key to the model and into its traces.
echo 'unset CPA_API_KEY' > "$CONF/shell-env.sh"

echo "== $COMMAND"
cat > "$COMMAND" <<WRAPPER
#!/usr/bin/env bash
# CodeBuddy CLI connected to the CPA gateway (cpa-sao, 60-install-codebuddy.sh).
set -a; . $CONF/key.env; set +a
export NODE_EXTRA_CA_CERTS=$CONF/ca.crt CODEBUDDY_ENV_FILE=$CONF/shell-env.sh
# Every scenario uses a model of the gateway; built-in models would need a CodeBuddy login.
export CODEBUDDY_MODEL="\${CODEBUDDY_MODEL:-$MODEL}" CODEBUDDY_SMALL_FAST_MODEL=$MODEL
export CODEBUDDY_BIG_SLOW_MODEL=$MODEL CODEBUDDY_CODE_SUBAGENT_MODEL=$MODEL
# No telemetry, automatic update or plugin marketplace, and no tool that publishes local
# files on the Internet. With these settings CodeBuddy connects to the gateway only.
export DISABLE_TELEMETRY=1 DISABLE_GALILEO=1 DISABLE_ERROR_REPORTING=1 DISABLE_AUTOUPDATER=1
export CODEBUDDY_SKIP_BUILTIN_MARKETPLACE=1 CODEBUDDY_ARTIFACT_ENABLED=0
exec $NODE $PREFIX/node_modules/@tencent-ai/codebuddy-code/bin/codebuddy "\$@"
WRAPPER
chmod 755 "$COMMAND"

echo "== ~/.codebuddy/models.json"
install -d -m 700 ~/.codebuddy
[[ ! -f ~/.codebuddy/models.json ]] || cp -p ~/.codebuddy/models.json ~/.codebuddy/models.json.bak-"$(date +%Y%m%d-%H%M%S)"
( umask 077; cat > ~/.codebuddy/models.json <<JSON
{
  "models": [
    {
      "id": "$MODEL", "name": "$MODEL (CPA)", "vendor": "Bailian",
      "url": "https://$HOST:$PORT/v1/chat/completions", "apiKey": "\${CPA_API_KEY}",
      "maxInputTokens": 120000, "maxOutputTokens": 8192, "supportsToolCall": true, "supportsImages": false,
      "relatedModels": {"lite": "$MODEL", "reasoning": "$MODEL", "longContext": "$MODEL", "subagent": "$MODEL"}
    },
    {
      "id": "$OTHER_MODEL", "name": "$OTHER_MODEL (CPA)", "vendor": "OpenAI",
      "url": "https://$HOST:$PORT/v1/chat/completions", "apiKey": "\${CPA_API_KEY}",
      "maxInputTokens": 120000, "maxOutputTokens": 8192, "supportsToolCall": true, "supportsImages": false,
      "relatedModels": {"lite": "$MODEL", "reasoning": "$MODEL", "longContext": "$MODEL", "subagent": "$MODEL"}
    }
  ],
  "availableModels": ["$MODEL", "$OTHER_MODEL"]
}
JSON
)

echo "== /etc/hosts"
if grep -qE "^[0-9.]+[[:space:]]+$HOST\$" /etc/hosts; then
  echo "already present: $(getent hosts "$HOST")"
else
  cp -p /etc/hosts /etc/hosts.bak-"$(date +%Y%m%d-%H%M%S)"
  printf '%s\n%s %s\n' "$HOSTS_MARK" "$NODE_IP" "$HOST" >> /etc/hosts
fi

echo "== check"
( set -a; . "$CONF/key.env"; set +a
  printf 'header = "Authorization: Bearer %s"\n' "$CPA_API_KEY" \
    | curl -sS --fail -K - --cacert "$CONF/ca.crt" "https://$HOST:$PORT/v1/models" >/dev/null ) \
  && echo "gateway reachable with the client key"
echo "installed: $("$COMMAND" --version < /dev/null)"
