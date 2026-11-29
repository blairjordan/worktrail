#!/usr/bin/env python3
"""Check generated project configuration with any installed released clients."""

import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

REPOSITORY = Path(__file__).resolve().parents[2]
ORIGIN = "http://localhost:8472"
ENDPOINT = ORIGIN + "/mcp"


def invoke(args, project, environment=None):
    return subprocess.run(args, cwd=project, env=environment, text=True, capture_output=True, timeout=20)


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def codex_smoke(executable, scratch, project, env):
    codex_home = scratch / "codex"
    codex_home.mkdir(mode=0o700)
    env = dict(env, CODEX_HOME=str(codex_home))
    version = invoke([executable, "--version"], project, env)
    require(version.returncode == 0, "could not get Codex CLI version")
    command = [executable, "mcp", "get", "worktrail", "--json"]
    untrusted = invoke(command, project, env)
    require(untrusted.returncode != 0, "Codex unexpectedly loaded an untrusted project entry")
    (codex_home / "config.toml").write_text(f'[projects.{json.dumps(str(project.resolve()))}]\ntrust_level = "trusted"\n')
    trusted = invoke(command, project, env)
    require(trusted.returncode == 0, "Codex did not load the trusted project entry")
    transport = json.loads(trusted.stdout)["transport"]
    require(transport["url"] == ENDPOINT and transport["type"] == "streamable_http",
            "Codex reported a different endpoint or transport")
    print(f"{version.stdout.strip()}: trusted project discovered Worktrail Streamable HTTP.")


def claude_smoke(executable, scratch, project, env):
    claude_home = scratch / "claude"
    claude_home.mkdir(mode=0o700)
    env = dict(env, CLAUDE_CONFIG_DIR=str(claude_home), DISABLE_TELEMETRY="1")
    version = invoke([executable, "--version"], project, env)
    require(version.returncode == 0, "could not get Claude Code version")
    found = invoke([executable, "mcp", "get", "worktrail"], project, env)
    require(found.returncode == 0 and "Pending approval" in found.stdout and ENDPOINT in found.stdout,
            "Claude Code did not report the generated project-scoped Worktrail entry pending approval")
    print(f"{version.stdout.strip()}: project Worktrail HTTP entry needs manual approval.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--worktrail", type=Path, default=REPOSITORY / "bin" / "worktrail")
    parser.add_argument("--cursor", help="optional path to the Cursor editor launcher")
    args = parser.parse_args()
    inherited = ("HOME", "PATH", "USER", "LOGNAME", "LANG", "LC_ALL", "TMPDIR")
    env = {key: os.environ[key] for key in inherited if key in os.environ}
    with tempfile.TemporaryDirectory(prefix="worktrail-config-") as directory:
        scratch = Path(directory)
        project = scratch / "project"
        project.mkdir()
        require(invoke(["git", "init", "--quiet"], project, env).returncode == 0, "git init failed")
        # This offline check uses init because connect purposely probes a live endpoint.
        init = invoke([args.worktrail.resolve(), "init", "--harness", "all", "--server", ORIGIN,
                       "--workspace", "personal", "--hooks=false"], project, env)
        require(init.returncode == 0, "worktrail init failed")

        if codex := shutil.which("codex"):
            codex_smoke(codex, scratch, project, env)
        else:
            print("Codex CLI unavailable.")
        if claude := shutil.which("claude"):
            claude_smoke(claude, scratch, project, env)
        else:
            print("Claude Code unavailable.")

        config = json.loads((project / ".cursor" / "mcp.json").read_text())
        require(config["mcpServers"]["worktrail"]["url"] == ENDPOINT, "Cursor project endpoint is wrong")
        cursor = args.cursor or shutil.which("cursor")
        default_mac_launcher = Path("/Applications/Cursor.app/Contents/Resources/app/bin/cursor")
        if not cursor and default_mac_launcher.is_file():
            cursor = str(default_mac_launcher)
        if cursor:
            version = invoke([cursor, "--version"], project, env)
            require(version.returncode == 0, "could not get Cursor editor version")
            print(f"Cursor {version.stdout.splitlines()[0]} installed. Generated project JSON validated.")
        else:
            print("Cursor editor launcher unavailable. Generated project JSON validated.")
        print("Configuration smoke only. A successful MCP tool call requires a live authorized server.")


if __name__ == "__main__":
    main()
