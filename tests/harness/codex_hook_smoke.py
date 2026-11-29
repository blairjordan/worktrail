#!/usr/bin/env python3
"""Verify a released Codex CLI receives the project startup brief before any tool call."""

import argparse
import json
import os
from pathlib import Path
import secrets
import shlex
import subprocess
import tempfile

from codex_smoke import (
    FIXTURE_KEY, FIXTURE_MODEL, PROMPT, REPOSITORY, WORKSPACE, configure_client,
    scripted_model, worktrail_call, worktrail_fixture,
)


def first_response(request, number, marker):
    items = request.get("input", [])
    if number != 1 or any(item.get("type") == "function_call_output" for item in items):
        raise ValueError("startup check must complete in one request without calling a tool")
    if not any(marker in json.dumps(item) and "attributed data" in json.dumps(item) for item in items):
        raise ValueError("the first model request lacked the attributed startup canary")
    return {"id": "msg_1", "type": "message", "role": "assistant", "status": "completed",
            "content": [{"type": "output_text", "text": marker, "annotations": []}]}


def run(args, scratch, origin, writer, reader):
    marker = "Startup check " + secrets.token_hex(12)
    note = worktrail_call(origin, writer, "note", {"body_md": marker})
    agent = worktrail_call(origin, reader, "brief", {})["agent"]
    if note["agent"] == agent or note["body_md"] != marker:
        raise RuntimeError("could not seed the independent writer's note")
    home, project = scratch / "codex", scratch / "project"
    home.mkdir(mode=0o700)
    project.mkdir()
    with scripted_model(marker, first_response) as (url, state):
        configure_client(args.worktrail, project, home, origin, url, None)
        subprocess.run([args.worktrail, "connect", "--dir", project, "--harness", "codex",
                        "--hooks=true", "--hook-bin", args.worktrail], check=True)
        # Vet the only hook before granting one-shot trust in this empty, disposable home.
        groups = json.loads((project / ".codex/hooks.json").read_text())["hooks"]
        if set(groups) != {"SessionStart"} or len(groups["SessionStart"]) != 1:
            raise RuntimeError("unexpected hook event or group")
        handlers = groups["SessionStart"][0]["hooks"]
        if (len(handlers) != 1 or handlers[0]["type"] != "command" or
            shlex.split(handlers[0]["command"]) != [str(args.worktrail), "hook", "codex",
              "session-start", "--server", origin, "--workspace", WORKSPACE, "--profile", "codex"]):
            raise RuntimeError("unexpected startup hook command")
        env = {key: os.environ[key] for key in ("PATH", "LANG", "TMPDIR") if key in os.environ}
        env.update(HOME=str(scratch), CODEX_HOME=str(home), WORKTRAIL_TOKEN=reader,
                   WORKTRAIL_DATA_DIR=str(scratch / "client"), WORKTRAIL_FIXTURE_KEY=FIXTURE_KEY)
        command = [args.codex, "exec", "--ephemeral", "--json", "--model", FIXTURE_MODEL,
                   "--sandbox", "read-only", "--disable", "plugins", "--disable", "shell_snapshot",
                   "--dangerously-bypass-hook-trust", "-c", "mcp_servers.worktrail.enabled=false",
                   "-c", 'shell_environment_policy.inherit="all"',
                   "-c", "shell_environment_policy.ignore_default_excludes=true", PROMPT]
        result = subprocess.run(command, cwd=project, env=env, text=True, capture_output=True,
                                stdin=subprocess.DEVNULL, timeout=args.timeout)
        if state["error"]:
            raise RuntimeError(state["error"])
        if result.returncode or state["calls"] != 1:
            raise RuntimeError(f"Codex exited {result.returncode} after {state['calls']} model requests")
        events = [json.loads(line) for line in result.stdout.splitlines() if line.strip()]
        items = [event.get("item", {}) for event in events if event.get("type") == "item.completed"]
        if not any(item.get("type") == "agent_message" and marker in item.get("text", "") for item in items):
            raise RuntimeError("the released client did not report the hook canary")
        followup = worktrail_call(origin, reader, "brief", {})
        if not any(event["id"] == note["id"] for event in followup["events"]):
            raise RuntimeError("the startup hook advanced the reader's acknowledgement")
    print("Released Codex delivered the attributed writer canary in its first model request with MCP disabled.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--worktrail", type=Path, default=REPOSITORY / "bin" / "worktrail")
    parser.add_argument("--codex", default="codex")
    parser.add_argument("--timeout", type=int, default=180)
    args = parser.parse_args()
    args.worktrail = args.worktrail.resolve()
    with tempfile.TemporaryDirectory(prefix="worktrail-codex-hook-") as directory:
        scratch = Path(directory)
        with worktrail_fixture(args.worktrail, scratch) as grants:
            run(args, scratch, *grants)


if __name__ == "__main__":
    main()
