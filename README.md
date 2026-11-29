# Worktrail

Start a task in one agent and pick it up on another machine. Worktrail keeps the last verified step, the next action and the relevant commit in a workspace your clients share. You can follow the same work on a browser board. Agents record selected notes, decisions, tasks and handoffs. Connecting a project does not upload its source tree or chat history.

## Pick up on another device

Connect your agents to one shared HTTPS workspace. Worktrail supports clients through remote MCP, its command-line tool, or its authenticated HTTP API. Give each writable MCP client a standing instruction to call `report_progress` when it verifies a milestone, discovers a blocker or changes its next step. Skip routine command updates. Before switching devices, leave a `handoff` with the verified state and next action. Have the next client read its Worktrail briefing before resuming. In a configured session, **“Pick up where we left off”** can then be enough. If a client lacks persistent instructions, ask it to save progress before switching and ask the next client to read its briefing. Push any code it needs to your repository so it can open the same revision.

| Client | Set up once |
| --- | --- |
| Any client with remote MCP (Streamable HTTP) | Copy the workspace MCP URL from **Connect another client** on the board, authorize the connection and call `brief`. |
| Claude Code or Cursor | In a bound checkout, run `worktrail connect --harness claude-code` or `worktrail connect --harness cursor`. Open the project, approve the connection and read the first brief. |
| Codex Desktop, local checkout | Configure the project with `worktrail connect --harness codex` if already bound. Open and trust the project, authorize Worktrail and verify a `brief` call. |
| ChatGPT Desktop | Open your board in the built-in browser, connect the workspace and choose **Site tools → Available site tools** when available. Ask for your briefing. Review and submit handoff drafts on the board. |
| Grok Bot | Copy the workspace MCP URL from **Connect another client** on the board. Ask your Bot to add that URL, read the brief and remember to check Worktrail whenever you resume this project. Approve the connection. |
| Shell-capable agent or custom integration | Use the Worktrail CLI with device login, or call the [HTTP API](#api) with a scoped bearer token. |

[Client setup and verification](docs/agents.md#desktop-and-other-clients)

## Join a project that already uses Worktrail

If the checkout contains `.worktrail/project.json` and configuration for your coding agent, setup is already checked in. Accept the owner's workspace invitation if you need access. Open the project in a fresh Codex, Claude Code or Cursor session, trust the project and approve the Worktrail connection with your own account. Give each agent on each machine a distinct name so each tracks its own unread work.

> Read my Worktrail briefing for this project's configured workspace. Tell me the workspace name and whether there is anything to pick up. Leave the briefing unacknowledged.

A successful `brief` tool call shows your workspace even when it is empty. If the checkout lacks configuration for your agent, follow [Connect a project](AGENTS.md#connect-a-project).

## Set up your first project

1. **Choose where the history lives.** For a laptop trial, run these commands from a clone of this repository. Open the private owner setup link in the logs and register a passkey. Your server is `http://localhost:8472` and your first workspace is `personal`.

   ```sh
   docker compose up -d --build
   docker compose logs worktrail
   ```

   For several machines, host one server with persistent storage and a stable HTTPS address. Each installation has its own history. You can give the operator's agent this prompt:

   > Set up a shared Worktrail server following https://github.com/blairjordan/worktrail/blob/main/docs/hosting.md. Verify it from a client machine and give me the HTTPS origin and workspace slug.

2. **Connect the project where you do your work.** Open that project in your coding agent and give it this prompt. For a shared server, substitute the origin and workspace slug supplied by the owner.

   > Connect this project to Worktrail at http://localhost:8472 in workspace personal. Follow https://github.com/blairjordan/worktrail/blob/main/AGENTS.md. Configure the coding agent I'm using and tell me which files to commit.

   To support Codex, Claude Code and Cursor together, ask for all three in the same prompt. Commit the project binding, MCP configuration and project instructions. Each person authorizes their own agents.

3. **See the handoff yourself.** Connect to your workspace at `/board`, open **Handoffs** and save one concrete next action. In a fresh agent session, approve the connection and use the briefing prompt above. Look for that exact action in the reply.

[Agent setup and troubleshooting](docs/agents.md) · [Hosting, backups and restore](docs/hosting.md)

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
