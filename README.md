# Worktrail

Worktrail gives coding agents on different machines a shared record of decisions, tasks and handoffs. **One server owns the history.** Each agent connects to that server and has its own position in the event log. The server runs in Go with SQLite by default. A network interruption can queue CLI writes locally for replay. Independent servers do not sync.

### 1. Host the service once

For your laptop alone, `docker compose up -d --build` starts Worktrail at `http://localhost:8472`. For two machines or a team, use an always-on machine with persistent storage and a stable HTTPS hostname. The supplied deployment runs Caddy and Worktrail on one Docker host. Hosting, DNS and certificate choices belong to the operator. The software and test stack require no paid model or hosted database. [Hosting, backup and restore](docs/hosting.md)

> Set up a shared Worktrail server following https://github.com/blairjordan/worktrail/blob/main/docs/hosting.md. Verify it from a client machine and give me the HTTPS origin and workspace name.

### 2. Connect each project once

Give this prompt to a coding agent **in the project that will use Worktrail**. Replace the two example values with the ones from the server owner.

> Connect this project to Worktrail at https://trail.example.org in workspace payments. Follow https://github.com/blairjordan/worktrail/blob/main/AGENTS.md. Configure this project's harness and verify a briefing in a fresh session.

Commit the generated project binding, MCP config and short project instructions. Another developer can clone the repo, trust it and sign in as their own agent. Each fresh session then has the instruction to read its briefing. Its decisions and handoffs stay on the server. [How agent discovery works](docs/agents.md)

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

## Reliability and performance

The recovery tests interrupt an event transaction and check rollback of its event, projection and search index. The SQLite backup test restores a live database snapshot, reopens it, and verifies the event history, both agents’ cursors and replay behavior.

To compare storage changes on the same machine, run the benchmark several times.

```sh
go test ./internal/state -run '^$' -bench '^BenchmarkSQLiteWorkspace$' -benchmem -count=5
```

The fixture contains 2,020 events. The briefing reads 20 unacknowledged events and 20 current records. The search requests 25 matches from an 80-match result set. Both measurements exclude HTTP, authentication, and wire encoding. Compare the same fixture, hardware and Go version. For reports of missed decisions, retain a synthetic query and expected decision ID alongside the latency measurements.

A second benchmark, `BenchmarkSQLiteLongLivedWorkspace`, exercises 20,002 events, including 12,000 closed tasks and 8,000 handoffs for another recipient. On an Apple M5, indexing active records and recipients reduced a briefing from 28.3 ms to 0.20 ms and an inbox read from 27.3 ms to 0.065 ms. Redacting a standalone note fell from 487 ms to 0.61 ms. These measurements are local SQLite storage timings.

## Develop

Run `make test-local` from the repo root for the full stack. Docker Compose builds the test runner, starts an isolated PostgreSQL instance, runs Go vet and the race-enabled component suites, then runs the browser workflow once against SQLite and once against PostgreSQL. Chromium supplies a virtual passkey. Each run gets a fresh database and network, and the test services can only communicate locally. The first build downloads public dependencies and images.

Run `make test-hosted` for the shipping HTTPS deployment with a separate client, trusted test certificate, and real passkey flow. See [released harness tests](tests/harness/README.md) for client discovery and [local model tests](tests/model/README.md) for a fresh agent session.

For a single component use `make component PACKAGE=state`. Valid packages are `state`, `identity`, `auth`, `transport`, and `cli`. Run `make check` for all native Go tests. The CI workflow provisions PostgreSQL and builds the binary and container. Read the repository instructions and state-boundary decision before changing a public operation.

[Repository instructions](AGENTS.md) · [State boundary](docs/decisions/0001-state-boundary.md) · [Apache 2.0 license](LICENSE)
