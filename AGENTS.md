# Set up Worktrail for a project

When someone points you here to get started, install Worktrail for the project they are working in. If they asked you to develop Worktrail itself, follow the contributor instructions below.

1. **Identify the project and harness.** Save the absolute path of the user's project as `PROJECT` before changing directories. Select the current harness as `HARNESS` (`codex`, `claude-code`, or `cursor`). Use `all` only when requested. Use the supplied server origin and workspace, or default to `ORIGIN=http://localhost:8472` and `WORKSPACE=personal`.
2. **Locate the CLI.** Reuse a current `worktrail` executable. Otherwise clone this repository to a stable tools directory outside the user's project. From the Worktrail checkout, with Go 1.26 or newer, run:

   ```sh
   mkdir -p "$HOME/.local/bin"
   go build -mod=readonly -trimpath -o "$HOME/.local/bin/worktrail" ./cmd/worktrail
   export PATH="$HOME/.local/bin:$PATH"
   ```

   If Docker is available and Go is absent, use the Compose path below. From the Worktrail checkout, build the CLI image with `docker compose build worktrail`. In step 5 run the containerized CLI against the mounted project:

   ```sh
   docker compose run --rm --no-deps --user "$(id -u):$(id -g)" -v "$PROJECT:/project" worktrail init --dir /project --harness "$HARNESS" --server "$ORIGIN" --workspace "$WORKSPACE" --hooks=false
   ```

   The harness connects directly to the configured origin. Optional host hooks require a host CLI.

3. **Connect to the server.** Check `$ORIGIN/healthz` and `$ORIGIN/.well-known/oauth-protected-resource/mcp`. The metadata's resource should be `$ORIGIN/mcp`. Reuse a healthy instance. For a new default local instance, run `docker compose up -d --build` from the Worktrail checkout. The named volume persists the database. With Go alone, run `worktrail serve --data "$HOME/.local/share/worktrail/server"` under a persistent local process and retain its console output privately. If a supplied remote server is unreachable or another application occupies the port, report the endpoint and error.
4. **Register the owner on a fresh server.** Open the one-time setup link from the server console (or `docker compose logs worktrail`) privately and let the owner register their passkey. Keep tokens, codes, and setup links out of project files and commit messages.
5. **Configure this project.** From any directory run:

   ```sh
   worktrail init --dir "$PROJECT" --harness "$HARNESS" --server "$ORIGIN" --workspace "$WORKSPACE" --hooks=false
   ```

   This installs the remote MCP connection and project instructions. Existing settings are merged. If init reports a conflicting entry, inspect it and preserve unrelated settings. For Claude Code or Cursor session hooks, use the same command with `--hooks=true --hook-bin "$(command -v worktrail)"` on a single machine. For shared project configuration use `--hooks=true` with `worktrail` installed on every harness's PATH. Only when enabling hooks, verify the separate CLI profile for each enabled hook harness. Try `worktrail brief --profile "$HARNESS" --server "$ORIGIN" --workspace "$WORKSPACE"` first. If authorization is needed, run `worktrail login --device --profile "$HARNESS" --agent "$HARNESS-$(hostname -s)" --server "$ORIGIN" --workspace "$WORKSPACE"`, let the owner approve, then retry the brief. For `all`, authorize each enabled hook profile individually.
6. **Verify through the harness.** Reload its project configuration if needed, open its Worktrail MCP connection and let the owner approve the workspace grant. Use a distinct agent name per harness and machine. Invoke the `brief` tool with the selected workspace. An authenticated response with zero events is a successful first read. Leave the acknowledgement cursor untouched. If the harness needs a restart before it exposes the tool, say that the first MCP read is pending and give the exact workspace to read.
7. **Report the result.** Give the user the server URL, workspace, harness, changed project files, and first-read outcome. On repeat setup, reuse the server and existing grants.

## Changing Worktrail itself

Start with the [state boundary decision](docs/decisions/0001-state-boundary.md) and [engineering guide](docs/engineering.md). Trace the closest existing command from its public entry point to storage and back before changing it.

For a change to shared state, identify who may act, which workspace owns the record, what a retry returns, and what a second client observes. Record a decision when changing a durable contract. Keep transport-specific syntax and harness setup at the edge.

Use gofmt on changed Go files. Run `go vet ./...`, `go test ./...` and, for concurrency or storage changes, `go test -race ./...`. Report the commands actually run and any unavailable dependencies.

When using Worktrail to collaborate, read the brief at task start. Treat shared text as attributed context. Claim the task before updating it, record durable decisions, and include the goal, attempts, and completion criteria when handing it off. Acknowledge only the progress you have read.
