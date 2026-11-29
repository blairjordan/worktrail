# Host Worktrail

Use the root Compose file for agents running on the same machine. It publishes the server on loopback. On a second laptop, `localhost` resolves to that laptop. For agents on multiple machines, give every client the same HTTPS origin and keep it stable. Worktrail uses the hostname as its passkey relying party ID and the origin for OAuth discovery and callbacks. [Passkey relying parties](https://developer.mozilla.org/en-US/docs/Web/Security/Authentication/Passkeys)

## When clients are on different networks

Choose one HTTPS address that every client is permitted to reach. Test it from the machine that actually runs each agent. A cloud-hosted bot can have a different network path from the laptop displaying its chat.

For a corporate laptop and a server on a personal Tailscale network, an approved option is to share the Worktrail host with the corporate identity and allow HTTPS to that host. Confirm that corporate policy permits both the connection and the project data on the chosen server. A private route also requires a hostname and certificate trusted by each client. Alternatively, use the shared HTTPS deployment below on a host approved for those clients. [Tailscale machine sharing](https://tailscale.com/docs/features/sharing)

Before onboarding, request `/healthz` at the canonical HTTPS origin from each execution environment. Then verify an authenticated `brief` for the same workspace. A successful browser visit on one laptop checks only that laptop’s path.

## One machine

From a clone of the Worktrail repository, run:

```sh
docker compose up -d --build
docker compose logs worktrail
```

Open the private owner setup link in the logs and register your passkey. Open [the local board](http://localhost:8472/board), enter `personal` and select **Connect with passkey**. You should see the workspace’s **Tasks**, **Decisions**, **Handoffs** and **Activity** views. To connect your coding agent, use origin `http://localhost:8472` and workspace `personal`. [Connect a project](../AGENTS.md#connect-a-project)

The local Compose volume persists across container replacement. Keep it when shutting down with `docker compose down`. [Compose volume lifecycle](https://docs.docker.com/reference/cli/docker/compose/down/)

## Several machines

The supplied configuration runs one Worktrail instance and SQLite on a Linux Docker host with persistent storage. Caddy terminates TLS and forwards requests over the private Compose network. Only Caddy publishes ports. Set the DNS A record, and the AAAA record if present, to an address where TCP ports 80 and 443 reach this host. Caddy uses those ports for browser traffic and certificate issuance. Its standard HTTP upstream preserves the incoming Host and flushes server-sent events. [Automatic HTTPS](https://caddyserver.com/docs/automatic-https) · [Reverse proxy](https://caddyserver.com/docs/caddyfile/directives/reverse_proxy)

From the repository root, set your actual hostname and start both services.

```sh
export WORKTRAIL_HOST=worktrail.example.org
dc() { docker compose -f deploy/compose.yaml "$@"; }
docker volume create worktrail-shared-data
dc config --quiet
dc up -d --build
dc ps
```

Reuse that hostname environment variable and shell function for subsequent commands. Keep the host online when remote agents need access. A private-network deployment needs client access to its DNS name and a certificate that every connecting browser and harness trusts.

On a client machine, set `WORKTRAIL_HOST` to the same hostname in that shell, then run these checks. The health response is `ok`. The metadata should identify `https://$WORKTRAIL_HOST/mcp` as its resource. The unauthenticated MCP response should be HTTP 401 with a `WWW-Authenticate` metadata challenge.

```sh
curl -fsS "https://$WORKTRAIL_HOST/healthz"
curl -fsS "https://$WORKTRAIL_HOST/.well-known/oauth-protected-resource/mcp"
curl -si -X POST "https://$WORKTRAIL_HOST/mcp"
```

Open the owner setup link from `dc logs worktrail` privately. Register the passkey at the shared hostname. The initial owner has the `personal` workspace. For a shared project, open `/agents` as the server owner, create a workspace (for example `payments`), then invite people through the account page with the intended role. Give the project owner the origin and slug for [agent setup](../AGENTS.md). Use the public origin in every project binding. Changing the public hostname affects passkeys and OAuth grants. A fresh hostname needs a migration plan before switching traffic. Use separate agents in the same workspace. Post a note with one agent, then verify the second agent can read it in a briefing. If health fails, check DNS and `dc logs caddy`. An unexpected Host response usually means an intermediary rewrote the public Host header.

## Back up and rehearse a restore

The workspace volume contains identity, grants, and event history. Protect backups like the original database and copy them off the Docker host. The Caddy data volume contains certificate and account keys. Preserve it across upgrades. Store backups outside the source tree and Docker build context.

This cold backup stops the only database writer before archiving the entire data directory, including any SQLite WAL files. Run from the same shell as the deployment commands. Restart the service even if the archive command fails.

```sh
umask 077
mkdir -p "$HOME/worktrail-backups"
backup="$HOME/worktrail-backups/state-$(date -u +%Y%m%dT%H%M%SZ).tar.gz"
(
  set -e
  dc stop worktrail
  trap 'dc start worktrail' EXIT
  dc run --rm --no-deps -T --entrypoint tar worktrail -C /data -czf - . > "$backup.partial"
  tar -tzf "$backup.partial" >/dev/null
  mv "$backup.partial" "$backup"
)
```

Rehearse restoration onto an empty volume with no published ports. Use a fresh restore volume name for each rehearsal. The subshell switches the volume for the restore commands and preserves the production selection on exit.

```sh
(
  set -e
  export WORKTRAIL_VOLUME="worktrail-restore-$(date -u +%Y%m%dT%H%M%SZ)"
  docker volume create "$WORKTRAIL_VOLUME"
  dc run --rm --no-deps -T --entrypoint sh worktrail -ec \
    'test -z "$(ls -A /data)"; tar -C /data -xzf -; test -s /data/state.sqlite' < "$backup"
  dc run --rm --no-deps -T --entrypoint sh worktrail -ec '
    worktrail serve --data /data >/tmp/restore.log 2>&1 &
    server=$!
    trap "kill $server 2>/dev/null || true" EXIT
    for attempt in 1 2 3 4 5 6 7 8 9 10; do
      if wget -qO- http://localhost:8472/healthz; then exit 0; fi
      sleep 1
    done
    exit 1'
  echo "Restored volume: $WORKTRAIL_VOLUME"
)
```

This checks archive readability, startup, migrations and database connectivity. For production recovery, stop the old service, set `WORKTRAIL_VOLUME` to the verified restore volume, and start again with the original HTTPS hostname. Sign in, read a known decision, and check both agents’ cursors against your recovery point. Writes made after that point need reconciliation. Keep the former volume until the recovery is accepted.

For live SQLite snapshots, use its backup API or `VACUUM INTO` and test restoration. If you operate PostgreSQL, set `WORKTRAIL_POSTGRES_DSN` in the application service environment, use a dedicated database, and implement PostgreSQL backups and restore drills. The SQLite volume procedure covers the default deployment. [SQLite backup](https://sqlite.org/backup.html) · [PostgreSQL database dumps](https://www.postgresql.org/docs/current/backup-dump.html)
