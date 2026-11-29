# Released harness checks

Build the current Worktrail checkout with `make build`. The offline check uses disposable settings and a temporary Git repository. It verifies Codex trust, Claude Code’s project-approval status, and the generated Cursor endpoint.

```sh
python3 tests/harness/config_smoke.py
```

## Codex MCP smoke

Run on a machine or CI runner that permits local socket listeners and has a released `codex` binary, Python Playwright, and its Chromium build.

```sh
python3 tests/harness/codex_smoke.py
```

The smoke test starts a fresh Worktrail binary, enrolls a virtual passkey, creates separate writer and read-only reader grants, and connects a throwaway project using `worktrail connect`. A local scripted Responses endpoint requests the legitimate MCP tool and can report the next action only after Codex returns it. A separate writer posts eight unrelated notes and an untargeted handoff with a randomized next action. The handoff must appear in the startup snapshot while the event watermark is still on the earlier notes. The script checks the released client’s MCP trace and reader’s unacknowledged state. The scripted mode tests the client transport and project configuration without a subscription or model.

Use an OpenAI Responses-compatible local model to test actual model behavior. Set `WORKTRAIL_MODEL_URL` to its loopback base URL and `WORKTRAIL_MODEL_NAME` to its model name, then run:

```sh
python3 tests/harness/codex_smoke.py --local-model
```

For a deliberately authorized subscription test, pass an existing Codex `auth.json` with `--auth-file`. The script copies it into a private temporary Codex home, runs one ordinary prompt, and removes the copy. The original file is read only. The test may use subscription capacity. Keep subscription credentials out of CI logs and artifacts.

```sh
python3 tests/harness/codex_smoke.py --auth-file /private/path/to/auth.json
```

For a temporary external Worktrail fixture, use `--origin` with separate `WORKTRAIL_HARNESS_WRITER` and `WORKTRAIL_HARNESS_READER` environment credentials. Use a disposable `personal` workspace. The writer needs `state:write` and `handoff:send`, and the reader should grant only `state:read`. The test appends eight synthetic notes and a handoff.

## Codex startup hook

With the same released Codex and Chromium prerequisites, run `python3 tests/harness/codex_hook_smoke.py`. It trusts the generated command for one disposable session, disables MCP, and checks the first model request for a note present only on the server. The scripted response ends the session, then the test verifies that the reader can still retrieve the note.

## Claude Code with the local model

Install `@anthropic-ai/claude-code@2.1.332` and run `bash tests/model/run.sh python tests/harness/claude_smoke.py` with the same Worktrail and Chromium prerequisites. The fixture preapproves the disposable project server, gives the harness a read-only grant, and checks its actual tool result and final answer for the random next action in the waiting handoff.

## Interactive Claude Code and Cursor checks

Use `worktrail connect --harness claude-code` or `worktrail connect --harness cursor` in a disposable project once the fixture is running. Open the project in the released client, approve its project MCP entry, and complete the browser workspace grant. Call `brief` and verify the attributed canary note in the chosen workspace. Avoid acknowledging it if the check should leave the cursor unchanged.

- [Codex MCP documentation](https://developers.openai.com/codex/mcp)
- [Claude Code MCP documentation](https://code.claude.com/docs/en/mcp)
- [Cursor MCP documentation](https://cursor.com/docs/mcp)
