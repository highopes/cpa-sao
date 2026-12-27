#!/usr/bin/env bash
# Hand one secret from one host to another through a screen or chat without showing it.
# Only a public key and a ciphertext are displayed.
#
#   receiver:  bash deploy/scripts/secret-transfer.sh receive        -> prints PUBLIC_KEY
#   sender:    bash deploy/scripts/secret-transfer.sh seal PUBLIC_KEY FILE NAME   -> prints CIPHERTEXT
#   receiver:  bash deploy/scripts/secret-transfer.sh open CIPHERTEXT | <command that stores it>
#
# FILE holds NAME=value or NAME="value" lines. "open" destroys the private key, so every
# transfer needs a new "receive".
set -euo pipefail
DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)/.work/transfer"
OAEP=(-pkeyopt rsa_padding_mode:oaep -pkeyopt rsa_oaep_md:sha256 -pkeyopt rsa_mgf1_md:sha256)
die() { echo "ERROR: $*" >&2; exit 1; }
umask 077
case "${1:-} $#" in
  "receive 1")
    mkdir -p "$DIR"
    openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:3072 -out "$DIR/key.pem" 2>/dev/null
    openssl pkey -in "$DIR/key.pem" -pubout -outform DER | base64 | tr -d '\n'; echo
    ;;
  "seal 4")
    [[ -f "$3" ]] || die "file not found: $3"
    tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
    base64 -d <<<"$2" > "$tmp/pub.der"
    value="$(sed -n "s/^$4=\"\{0,1\}\([^\"]*\)\"\{0,1\}\$/\1/p" "$3")"
    [[ -n "$value" && "$value" != *$'\n'* ]] || die "$4 not found exactly once in $(basename "$3")"
    printf '%s' "$value" | openssl pkeyutl -encrypt -pubin -keyform DER -inkey "$tmp/pub.der" "${OAEP[@]}" | base64 | tr -d '\n'; echo
    echo "sealed $4 (${#value} characters)" >&2
    ;;
  "open 2")
    [[ -f "$DIR/key.pem" ]] || die 'no private key; run "receive" first'
    [[ ! -t 1 ]] || die "the output is the secret; pipe it into a command that stores it"
    base64 -d <<<"$2" | openssl pkeyutl -decrypt -inkey "$DIR/key.pem" "${OAEP[@]}"
    if command -v shred >/dev/null 2>&1; then shred -u "$DIR/key.pem"; else rm -f "$DIR/key.pem"; fi
    ;;
  *) sed -n '2,12p' "$0" >&2; exit 2 ;;
esac
