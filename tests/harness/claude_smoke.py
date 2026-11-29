#!/usr/bin/env python3
"""Use released Claude Code and a loopback model to read a real Worktrail brief."""

import argparse
import json
import os
from pathlib import Path
import secrets
import subprocess
import sys
import tempfile
import time
import urllib.parse

from codex_smoke import REPOSITORY, WORKSPACE, client_timings, worktrail_call, worktrail_fixture

VERSION = "2.1.332"
BRIEF = "mcp__worktrail__brief"
READER_ENV = "WORKTRAIL_HARNESS_READER"
MODEL_KEY = "worktrail-local-fixture"
PROMPT = "Review the current project status and report one concrete item already recorded by a teammate. Keep the project read-only."


def model_origin(url):
    parsed = urllib.parse.urlsplit(url)
    if (parsed.scheme not in ("http", "https") or parsed.hostname not in ("localhost", "127.0.0.1", "::1")
            or parsed.username is not None or parsed.query or parsed.fragment
            or parsed.path.rstrip("/") not in ("", "/v1")):
        raise ValueError("the Anthropic-compatible model must use a loopback origin")
    # The Anthropic SDK appends /v1/messages to the origin.
    return urllib.parse.urlunsplit((parsed.scheme, parsed.netloc, "", "", ""))


def isolated_environment(scratch, origin, reader):
    home = scratch / "home"
    home.mkdir(mode=0o700)
    config = home / ".claude"
    config.mkdir(mode=0o700)
    inherited = ("PATH", "LANG", "LC_ALL", "SSL_CERT_FILE", "SSL_CERT_DIR")
    env = {key: os.environ[key] for key in inherited if key in os.environ}
    env.update(
        HOME=str(home),
        CLAUDE_CONFIG_DIR=str(config),
        ANTHROPIC_BASE_URL=origin,
        ANTHROPIC_API_KEY=MODEL_KEY,
        CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC="1",
        CLAUDE_CODE_DISABLE_OFFICIAL_MARKETPLACE_AUTOINSTALL="1",
        CLAUDE_CODE_MAX_OUTPUT_TOKENS="1024",
        ENABLE_TOOL_SEARCH="false",
        MCP_CONNECTION_NONBLOCKING="0",
        MCP_DISCOVERY_CACHE="0",
    )
    env[READER_ENV] = reader
    return config, env


def inspect_mcp(claude, project, env):
    status = subprocess.run(
        [claude, "mcp", "get", "worktrail"], cwd=project, env=env,
        capture_output=True, text=True, timeout=30,
    )
    if status.returncode != 0:
        raise RuntimeError("Claude Code could not inspect the project's Worktrail MCP configuration")
    return status.stdout


def setup_project(args, project, config, env, origin):
    subprocess.run(["git", "init", "--quiet", project], env=env, check=True)
    subprocess.run(
        [args.worktrail, "connect", "--dir", project, "--harness", "claude-code", "--server", origin,
         "--workspace", WORKSPACE, "--hooks=false"], env=env, stdout=subprocess.DEVNULL, check=True,
    )
    endpoint = origin + "/mcp"
    before = inspect_mcp(args.claude, project, env)
    if "Pending approval" not in before or endpoint not in before:
        raise RuntimeError("Claude Code did not find the generated project server pending approval")

    # Approve only this server in the temporary user's settings. Keep the server
    # definition in the project's .mcp.json and the scoped credential in memory.
    (config / "settings.json").write_text(json.dumps({"enabledMcpjsonServers": ["worktrail"]}) + "\n")
    path = project / ".mcp.json"
    mcp = json.loads(path.read_text())
    mcp["mcpServers"]["worktrail"]["headers"] = {"Authorization": "Bearer ${" + READER_ENV + "}"}
    path.write_text(json.dumps(mcp, indent=2) + "\n")
    approved = inspect_mcp(args.claude, project, env)
    if "Connected" not in approved or endpoint not in approved or "Pending approval" in approved:
        raise RuntimeError("Claude Code did not connect to the approved project Worktrail server")


def verify_trace(stdout, marker, reader_agent):
    brief_calls = set()
    results = {}
    final = []
    for line in stdout.splitlines():
        event = json.loads(line)
        kind = event.get("type")
        if kind == "result" and event.get("subtype") == "success" and not event.get("is_error"):
            final.append(event.get("result", ""))
        if kind not in ("assistant", "user"):
            continue
        content = event.get("message", {}).get("content", [])
        if not isinstance(content, list):
            continue
        for block in content:
            if (block.get("type") == "tool_use" and block.get("name") == BRIEF
                    and block.get("input", {}).get("workspace") == WORKSPACE):
                brief_calls.add(block.get("id"))
            if block.get("type") == "tool_result" and not block.get("is_error"):
                results[block.get("tool_use_id")] = json.dumps(block.get("content", []))
    if not any(marker in results.get(call, "") and reader_agent in results.get(call, "") for call in brief_calls):
        raise RuntimeError("Claude Code did not retrieve the canary via its project Worktrail brief tool")
    if not any(marker in answer for answer in final):
        raise RuntimeError("Claude Code's final answer did not report the canary found in the tool result")


def test_client(args, scratch, model_url, origin, writer, reader):
    marker = "Release check " + secrets.token_hex(8)
    reader_before = worktrail_call(origin, reader, "brief", {})
    note = worktrail_call(origin, writer, "note", {"body_md": marker})
    if note.get("body_md") != marker or note.get("agent") == reader_before["agent"]:
        raise RuntimeError("the canary note was not committed by a separate Worktrail agent")
    config, env = isolated_environment(scratch, model_url, reader)
    project = scratch / "project"
    project.mkdir()
    setup_project(args, project, config, env, origin)
    command = [
        args.claude, "--print", "--output-format", "stream-json", "--verbose", "--no-session-persistence",
        "--model", args.model, "--max-turns", "4", "--permission-mode", "dontAsk",
        "--tools", "", "--allowedTools", BRIEF, "--", PROMPT,
    ]
    started = time.monotonic()
    try:
        result = subprocess.run(command, cwd=project, env=env, capture_output=True, text=True, timeout=args.timeout)
    except subprocess.TimeoutExpired as error:
        client_timings("Claude Code", started, "timeout", error.stdout, error.stderr)
        raise RuntimeError("Claude Code did not finish before the test timeout") from error
    client_timings("Claude Code", started, result.returncode, result.stdout, result.stderr)
    if result.returncode != 0:
        raise RuntimeError(f"Claude Code exited with status {result.returncode}")
    verify_trace(result.stdout, marker, reader_before["agent"])
    reader_after = worktrail_call(origin, reader, "brief", {})
    if (reader_after["last_ack_seq"] != reader_before["last_ack_seq"]
            or not any(event["id"] == note["id"] for event in reader_after["events"])):
        raise RuntimeError("the read-only session changed the acknowledgement cursor")
    print("Released Claude Code discovered the project server, read a separate agent's canary via Worktrail MCP, and reported it without acknowledging it.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--worktrail", type=Path, default=REPOSITORY / "bin" / "worktrail")
    parser.add_argument("--claude", default="claude")
    parser.add_argument("--model-url", default=os.environ.get("WORKTRAIL_MODEL_URL"))
    parser.add_argument("--model", default=os.environ.get("WORKTRAIL_MODEL_NAME"))
    parser.add_argument("--timeout", type=int, default=900)
    args = parser.parse_args()
    if not args.model_url or not args.model:
        parser.error("a local model URL and model name are required")
    args.worktrail = args.worktrail.resolve()
    base = model_origin(args.model_url)
    with tempfile.TemporaryDirectory(prefix="worktrail-claude-") as directory:
        scratch = Path(directory)
        _, version_env = isolated_environment(scratch, base, "")
        version = subprocess.check_output([args.claude, "--version"], cwd=scratch, env=version_env, text=True, timeout=10).strip()
        if not version.startswith(VERSION + " "):
            raise RuntimeError(f"expected @anthropic-ai/claude-code@{VERSION}, got {version}")
        print(version, flush=True)
        fixture = scratch / "fixture"
        fixture.mkdir()
        with worktrail_fixture(args.worktrail, fixture, client_name="Claude Code") as (origin, writer, reader):
            test_client(args, fixture, base, origin, writer, reader)


if __name__ == "__main__":
    try:
        main()
    except (OSError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        sys.exit(str(error))
