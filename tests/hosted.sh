#!/bin/sh
# Exercise the shipping deployment with two independent clients and a private test CA.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
export WORKTRAIL_TEST_DIR="$tmp" WORKTRAIL_HOST=trail.example.test
project=worktrail-hosted-$(basename "$tmp" | tr -cd '[:alnum:]' | tr '[:upper:]' '[:lower:]')
source_volume="${project}-data"
restore_volume="${project}-restored"
export WORKTRAIL_VOLUME="$source_volume"
dc() { docker compose -p "$project" -f "$root/deploy/compose.yaml" -f "$root/tests/hosted.yaml" "$@"; }
cleanup() {
    dc down --volumes --remove-orphans >/dev/null
    for volume in "$source_volume" "$restore_volume"; do
        if docker volume inspect "$volume" >/dev/null 2>&1; then docker volume rm "$volume" >/dev/null; fi
    done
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

# Rehearse the documented cold archive with the only writer stopped.
dc stop worktrail
dc run --rm --no-deps -T --entrypoint tar worktrail -C /data -czf - . > "$tmp/backup.partial"
tar -tzf "$tmp/backup.partial" >/dev/null
mv "$tmp/backup.partial" "$tmp/backup.tar.gz"
export WORKTRAIL_VOLUME="$restore_volume"
docker volume create "$restore_volume" >/dev/null
dc run --rm --no-deps -T --entrypoint sh worktrail -ec \
    'test -z "$(ls -A /data)"; tar -C /data -xzf -; test -s /data/state.sqlite' < "$tmp/backup.tar.gz"
dc up -d --no-deps --force-recreate worktrail
actual_volume=$(docker inspect --format '{{range .Mounts}}{{if eq .Destination "/data"}}{{.Name}}{{end}}{{end}}' "$(dc ps -q worktrail)")
test "$actual_volume" = "$restore_volume"
dc run --rm --no-deps -T client python tests/browser_flow.py --verify-recovery
