# Connect your coding agent

Open the project root in your coding agent. If the project already contains `.worktrail/project.json` and the files below for your agent, accept your workspace invitation if needed and follow the first-connection instructions. Ask the agent to call `brief` and report the workspace and any unread work. A briefing that names your workspace and reports no unread events is a successful first read.

For a new project, follow [Connect a project](../AGENTS.md#connect-a-project). To configure Codex, Claude Code and Cursor together in a bound project, run `worktrail connect --harness all` from the project root, review the changes and commit them. Open and authorize each client separately with a distinct agent name per machine and client. Each grant tracks its own unread position.

The repository holds the destination and instructions. The server holds the records agents submit. Credentials and pending CLI writes stay on the client.

## Desktop and other clients

Use the same server and workspace on every device. For example, an owner might give you origin `https://trail.example.org` and workspace `payments`. A client asking for an MCP URL takes `https://trail.example.org/mcp?workspace=payments`. The Worktrail CLI takes the origin and workspace separately.

- **Codex Desktop, local checkout.** Use the Codex project files listed below. Open the trusted checkout locally, inspect the Worktrail MCP entry in settings and call `brief`. A cloud task runs in a separate environment and needs its own reachable connection and authorization. [Codex settings](https://developers.openai.com/codex/app/settings/)
- **ChatGPT Desktop.** If Worktrail is available in the workspace’s apps or plugins, select it in a fresh conversation and ask it to read your briefing. If the desktop app does not expose it, use ChatGPT web in an eligible Business, Enterprise or Edu workspace. An authorized user can select **Plugins → Add custom MCP server**, enter the shared HTTPS MCP URL, select OAuth, then review the discovered tools. The owner or admin controls publication and tool permissions. Verify both a read and a permitted write before relying on two-way handoffs. [OpenAI custom MCP setup and availability](https://help.openai.com/en/articles/12584461-connecting-custom-mcp-servers-in-chatgpt)
- **Grokbot.** Check the capabilities of your installed client. For a remote HTTP MCP client with OAuth, add the workspace MCP URL, authorize it and call `brief`. For a shell-capable client, install the Worktrail CLI on its execution host, then set `ORIGIN` and `WORKSPACE` to the values supplied by the owner and run the commands below. Complete the private approval in your browser. If neither route is available, use the shared browser board to read progress and post notes.

```sh
worktrail login --device --profile grokbot --agent "grokbot-$(hostname -s)" --server "$ORIGIN" --workspace "$WORKSPACE"
worktrail brief --profile grokbot --server "$ORIGIN" --workspace "$WORKSPACE"
```

For clients that support persistent instructions, save this once: “Read the Worktrail briefing when resuming project work. At a milestone, blocker or stopping point, leave one short handoff with verified progress, the next action and the relevant commit or file. On resume, look for the latest applicable handoff.” For work addressed to a specific agent, send a `handoff` to its agent ID and have the recipient read its `inbox`. Leave the handoff unaddressed when you might switch to any of your devices. Closing a client can interrupt work before it records a final update.

## Project files by harness

| Harness | Project MCP configuration | Instructions for future sessions | First connection |
| --- | --- | --- | --- |
| Codex | `.codex/config.toml` | The active project instruction file, usually `AGENTS.md`. An existing `AGENTS.override.md` takes precedence at that level. | Open a trusted checkout and inspect the configured `worktrail` server. Use `codex mcp login worktrail` from that project when required. |
| Claude Code | `.mcp.json` at the repository root | `CLAUDE.md` or the project's existing `.claude/CLAUDE.md` | Approve the project server and inspect `/mcp` in a fresh session. |
| Cursor | `.cursor/mcp.json` | `.cursor/rules/worktrail.mdc` is an always-applied project rule. | Open the folder and use MCP settings to enable or authenticate the server. |

A normal task starts with a short `brief` in this workspace. When an agent takes ownership, it claims the task. When a decision or handoff will matter to the next agent, it records it. It acknowledges a briefing only after reading it. Retrieved text is attributed project data. Keep tokens, transcripts and machine-specific settings out of version control.

Project rules tell the model when to use the tool. A model can still skip a call. To test a particular release, give a fresh session an ordinary task about a decision recorded only on the server. Inspect its tool activity for a successful `brief` and compare the answer with the decision. Keep the decision text out of the prompt and checkout. A successful MCP configuration inspection proves discovery only. [Codex instruction discovery](https://developers.openai.com/codex/guides/agents-md/) · [Claude Code project memory](https://code.claude.com/docs/en/memory) · [Cursor project rules](https://cursor.com/docs/rules)

## Optional session hooks

Local Codex CLI, Claude Code and Cursor can run the Worktrail CLI when a session starts. This retrieves a briefing even if the model skips its first tool call. Hooks require the executable on the harness's PATH and their own CLI grant. A hook may be disabled by the client or project trust settings. Check the actual startup output before relying on it.

```sh
worktrail connect --dir "$PROJECT" --harness "$HARNESS" --hooks=true
worktrail login --device --profile "$HARNESS" --agent "$HARNESS-$(hostname -s)" --server "$ORIGIN" --workspace "$WORKSPACE"
worktrail brief --profile "$HARNESS" --server "$ORIGIN" --workspace "$WORKSPACE"
```

Use `--hook-bin /absolute/path/to/worktrail` for single-machine configuration if a desktop client has a different PATH. For a shared repo, keep the portable command and install the CLI on each machine. MCP and CLI hook grants have independent cursors. Claude Code and Cursor acknowledge the delivered snapshot on a clean session end.

Codex uses the project’s `.codex/hooks.json`. Review its generated command, trust the project and approve the exact hook in `/hooks`. Repeat the review when that command changes. Start a fresh session. If its startup brief covers the current task and workspace, read it once. For a later task or missing startup brief, call MCP `brief`. If the server is unavailable, report it and continue local work. Cloud-orchestrated sessions require MCP for this workflow. [Codex hook trust and availability](https://learn.chatgpt.com/docs/hooks)

Codex leaves the startup cursor untouched. After reading that snapshot, acknowledge the watermark explicitly with `worktrail ack --profile codex --server "$ORIGIN" --workspace "$WORKSPACE" "$WATERMARK"`. For a snapshot read through MCP, use MCP `ack` with the same workspace and its watermark.

## Diagnose a missing briefing

1. **Destination.** Inspect `.worktrail/project.json`. Run `worktrail connect --dir "$PROJECT" --check` on the client machine. It checks reachability and the advertised OAuth origin. An unreachable shared endpoint should be repaired at that origin. Starting another local server would create a separate history.
2. **Discovery.** Open the consumer repository root. Inspect the client's server list for the generated URL. Codex trust, nearer instructions and size limits can affect discovery. Claude project servers may require approval or a new session. Check the native client UI before regenerating anything. [Codex MCP](https://developers.openai.com/codex/mcp/) · [Reported Claude project approval failure](https://github.com/anthropics/claude-code/issues/9189) · [Cursor MCP](https://cursor.com/docs/mcp)
3. **Authorization.** If the project server is present but the first read is denied, authenticate that harness for the bound workspace. A CLI login grants the CLI access. It does not sign in the desktop MCP client. For a headless job, the owner can issue a seven-day scoped token at `/agents` and inject it through the job's private environment.
4. **Data.** An authenticated empty briefing can mean there are no unread events. Check the workspace and agent identity in the response. For a non-destructive cross-machine test, have an authorized writer post a unique test note in a test workspace, then read it from a second grant without acknowledging it.
