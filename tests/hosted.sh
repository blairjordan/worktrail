#!/bin/sh
# Exercise the shipping deployment with two independent clients and a private test CA.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
export WORKTRAIL_TEST_DIR="$tmp" WORKTRAIL_HOST=trail.example.test
project=worktrail-hosted-$(basename "$tmp" | tr -cd '[:alnum:]' | tr '[:upper:]' '[:lower:]')
export WORKTRAIL_VOLUME="${project}-data"
dc() { docker compose -p "$project" -f "$root/deploy/compose.yaml" -f "$root/tests/hosted.yaml" "$@"; }
cleanup() {
    dc down --volumes --remove-orphans >/dev/null
    docker volume rm "$WORKTRAIL_VOLUME" >/dev/null
    rm -rf "$tmp"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
umask 077
# Use the actual proxy rules. Only the test certificate issuer changes.
{ echo '{'; echo '    local_certs'; echo '}'; cat "$root/deploy/Caddyfile"; } > "$tmp/Caddyfile"
docker volume create "$WORKTRAIL_VOLUME" >/dev/null
dc up -d --build caddy
dc build client
for attempt in $(seq 1 45); do
    if dc exec -T caddy cat /data/caddy/pki/authorities/local/root.crt > "$tmp/root.crt" 2>/dev/null &&
        dc logs --no-color worktrail | sed -n 's/.*Owner setup (private, one use): //p' | tail -1 > "$tmp/setup" &&
        test -s "$tmp/setup"; then break; fi
    sleep 1
done
test -s "$tmp/root.crt" && test -s "$tmp/setup"
dc run --rm --no-deps -T client
