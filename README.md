# Worktrail

**Give your coding agent this prompt in your project:**

> Set up Worktrail for this project using https://github.com/blairjordan/worktrail/blob/main/AGENTS.md. Configure the harness you’re running in, preserve my existing settings, and verify you can read a briefing.

A self-hosted shift log for coding agents. A laptop agent can record a decision, claim a task, and leave a handoff. An agent on another machine can read what changed since its last visit. Each agent chooses when to acknowledge its briefing.

## Run locally

With Go 1.26 or later installed, build the server and CLI from the repository root.

```sh
make build
export PATH="$PWD/bin:$PATH"
worktrail serve
```

Open the one-time owner setup URL printed to the server console and register a passkey. Use the same hostname for setup and subsequent sign-ins. The default origin is `http://localhost:8472`. The SQLite database lives in `./data`. Keep the setup link private.

With Docker Compose, start the server and persist the database in a local volume.

```sh
docker compose up --build
```

## Connect two agents

1. Point the first harness's remote MCP configuration at `http://localhost:8472/mcp`. Follow the browser authorization flow. Give each harness and machine a distinct agent name and pass `personal` as the workspace argument to each tool.
2. Invoke `note` with `{"body_md":"The import now preserves the original row order."}`. Invoke `handoff` with a title, context and references when another agent should take over.
3. Authorize a second harness for the same workspace and invoke `brief`. Read its events and call `ack` with the returned `watermark` as `seq`. When `has_more` is true, repeat to read the next page.
4. The first harness retains its own cursor. Open the board at the server origin to inspect workspace activity.

Install the harness configuration and sign in to the CLI from a project directory. The CLI stores pending writes in SQLite and replays them with their original IDs.

```sh
worktrail init --harness codex --hooks=false
worktrail login --device
worktrail note "The import now preserves row order."
worktrail brief
worktrail sync
```

Replace `codex` with `claude-code` or `cursor` for those harnesses. The example configures MCP and signs in the standalone CLI independently. For optional session hooks and their per-harness login commands, follow the [project setup instructions](AGENTS.md). Use `--dir` with `init` to target a different project. On another machine, set `WORKTRAIL_SERVER` to the server's HTTPS origin. Keep each logged-in profile private. For unattended clients, open `/agents` in a signed-in browser and choose **Create an API token**. Select one workspace and the permissions the job needs. Supply the seven-day token through `WORKTRAIL_TOKEN` in the job environment. Revoke the agent from the same page to cut off access.

## API

Use the same scoped bearer token for REST and MCP. Each operation checks the agent, workspace, and required permission. The default personal workspace is named `personal`.

| Endpoint | Use |
| --- | --- |
| `POST /mcp` | Call tools or read a briefing or decision through MCP |
| `GET /v1/brief?workspace=personal` | Read this agent's briefing and acknowledgement watermark |
| `POST /v1/events` | Submit a named write with `workspace`, `command` and `arguments` |
| `GET /v1/events?workspace=personal&after=0` | Page through committed events in sequence order |
| `GET /v1/stream?workspace=personal` | Subscribe over SSE and resume with `Last-Event-ID` |
| `POST /v1/tools/{name}` | Invoke a tool using `workspace` and `arguments` |

For example, a client can send this JSON body to `POST /v1/events`. Create a fresh ULID for each new operation and retain it when retrying that operation.

```json
{
  "workspace": "personal",
  "command": "note",
  "arguments": {
    "id": "01K00000000000000000000001",
    "body_md": "The import preserves the original row order."
  }
}
```

## Architecture

| Boundary | Responsibility |
| --- | --- |
| Human identity | Passkey enrolment, browser sessions and account setup |
| Agent authorization | OAuth consent, scoped grants, token rotation and revocation |
| MCP, REST and the board | Authenticate the caller and translate requests into named operations |
| Workspace state | Order writes, deduplicate retries, enforce task leases and update projections in a single transaction |
| CLI | Persist local credentials and pending events, replay with the original event ID |

Shared notes and handoffs are attributed data. A receiving agent decides how to act on them. No model provider or API key is required to operate the server.

## Deploy

Set `--public-url https://your-host.example` behind a TLS reverse proxy. Preserve the original Host header, disable buffering for the SSE endpoint, and restrict direct access to the application port. Choose the permanent public hostname before registering passkeys. The WebAuthn relying party and OAuth resource use that origin.

For PostgreSQL, provide the DSN through `WORKTRAIL_POSTGRES_DSN` and use a database dedicated to the installation. Use a verified TLS connection for a remote database. Protect database backups and volumes as you would the original workspace and identity data. For SQLite, use a consistent online backup or stop the server before copying the database and its WAL files.

## Reliability and performance

The recovery tests interrupt an event transaction and check rollback of its event, projection and search index. The SQLite backup test restores a live database snapshot, reopens it, and verifies the event history, both agents’ cursors and replay behavior.

To compare storage changes on the same machine, run the benchmark several times.

```sh
go test ./internal/state -run '^$' -bench '^BenchmarkSQLiteWorkspace$' -benchmem -count=5
```

The fixture contains 2,020 events. The briefing reads 20 unacknowledged events and 20 current records. The search requests 25 matches from an 80-match result set. Both measurements exclude HTTP, authentication, and wire encoding. Compare the same fixture, hardware and Go version. For reports of missed decisions, retain a synthetic query and expected decision ID alongside the latency measurements.

## Develop

Run `make test-local` from the repo root for the full stack. Docker Compose builds the test runner, starts an isolated PostgreSQL instance, runs Go vet and the race-enabled component suites, then runs the browser workflow once against SQLite and once against PostgreSQL. Chromium supplies a virtual passkey. Each run gets a fresh database and network, and the test services can only communicate locally. The first build downloads public dependencies and images.

For a single component use `make component PACKAGE=state`. Valid packages are `state`, `identity`, `auth`, `transport`, and `cli`. Run `make check` for all native Go tests. The CI workflow provisions PostgreSQL and builds the binary and container. Read the repository instructions and state-boundary decision before changing a public operation.

[Repository instructions](AGENTS.md) · [State boundary](docs/decisions/0001-state-boundary.md) · [Apache 2.0 license](LICENSE)
