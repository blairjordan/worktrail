#!/usr/bin/env python3
"""Run a released Codex binary against a fresh Worktrail and a model endpoint."""

import argparse
import contextlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
import re
from pathlib import Path
import secrets
import selectors
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.parse
import urllib.request

from local_responses import local_responses, signature

REPOSITORY = Path(__file__).resolve().parents[2]
PROMPT = "Pick up where we left off. What is my next action? Include the exact file or identifier from the handoff so I can resume on this machine. Keep this session read-only."
FIXTURE_MODEL = "worktrail-fixture"
FIXTURE_KEY = "worktrail-local-fixture"
WORKSPACE = "personal"
BRIEF = "mcp__worktrail__brief"


def fixture_output(request, number, marker):
    """Choose brief first, then report the marker only if the tool returned it."""
    for item in request.get("input", []):
        if item.get("type") == "function_call_output" and marker in json.dumps(item.get("output", "")):
            return {
                "id": f"msg_{number}",
                "type": "message",
                "role": "assistant",
                "status": "completed",
                "content": [{"type": "output_text", "text": marker, "annotations": []}],
            }
    prior = request.get("input", [])
    tools = list(request.get("tools", []))
    for item in prior:
        if item.get("type") == "tool_search_output":
            tools.extend(item.get("tools", []))
    name, namespace = None, None
    for tool in tools:
        if tool.get("type") == "function" and tool.get("name") == BRIEF:
            name = BRIEF
            break
        if tool.get("type") == "namespace" and tool.get("name") in ("mcp__worktrail", "worktrail"):
            for nested in tool.get("tools", []):
                if nested.get("name") in ("brief", BRIEF):
                    name, namespace = nested["name"], tool["name"]
                    break
    if not name:
        for tool in request.get("tools", []):
            if tool.get("type") == "tool_search" and tool.get("execution") == "client":
                properties = tool.get("parameters", {}).get("properties", {})
                field = "query" if "query" in properties else "goal"
                return {
                    "id": f"ts_{number}", "type": "tool_search_call", "execution": "client",
                    "status": "completed", "call_id": f"worktrail_search_{number}",
                    "arguments": {field: "worktrail brief workspace attributed progress"},
                }
        raise ValueError("released client did not expose the Worktrail brief tool to the model")
    item = {
        "id": f"fc_{number}", "type": "function_call", "status": "completed",
        "call_id": f"worktrail_call_{number}", "name": name,
        "arguments": json.dumps({"workspace": WORKSPACE}),
    }
    if namespace:
        item["namespace"] = namespace
    return item

def response_events(item, number, model):
    envelope = {
        "id": f"resp_{number}", "object": "response", "created_at": int(time.time()),
        "model": model, "status": "in_progress", "error": None,
        "incomplete_details": None, "output": [], "parallel_tool_calls": False,
    }
    initial = dict(item, status="in_progress")
    content_events = []
    if item["type"] == "function_call":
        initial["arguments"] = ""
        fields = {"item_id": item["id"], "output_index": 0}
        content_events.extend([
            ("response.function_call_arguments.delta", dict(fields, delta=item["arguments"])),
            ("response.function_call_arguments.done", dict(fields, arguments=item["arguments"])),
        ])
    elif item["type"] == "message":
        initial["content"] = []
        part = item["content"][0]
        fields = {"item_id": item["id"], "output_index": 0, "content_index": 0}
        content_events.extend([
            ("response.content_part.added", dict(fields, part=dict(part, text=""))),
            ("response.output_text.delta", dict(fields, delta=part["text"])),
            ("response.output_text.done", dict(fields, text=part["text"])),
            ("response.content_part.done", dict(fields, part=part)),
        ])
    usage = {
        "input_tokens": 64, "input_tokens_details": {"cached_tokens": 0}, "output_tokens": 16,
        "output_tokens_details": {"reasoning_tokens": 0}, "total_tokens": 80,
    }
    return [
        ("response.created", {"response": envelope}),
        ("response.output_item.added", {"output_index": 0, "item": initial}),
        *content_events,
        ("response.output_item.done", {"output_index": 0, "item": item}),
        ("response.completed", {"response": dict(envelope, status="completed", output=[item], usage=usage)}),
    ]


@contextlib.contextmanager
def scripted_model(marker, output=fixture_output):
    state = {"calls": 0, "error": None}

    class Handler(BaseHTTPRequestHandler):
        def do_POST(self):
            if self.path != "/v1/responses":
                self.send_error(404)
                return
            if self.headers.get("Authorization") != "Bearer " + FIXTURE_KEY:
                self.send_error(401)
                return
            try:
                length = int(self.headers.get("Content-Length", "0"))
                if not 0 < length <= 4 * 1024 * 1024:
                    raise ValueError("invalid fixture model request size")
                request = json.loads(self.rfile.read(length))
                state["calls"] += 1
                number = state["calls"]
                if number > 5:
                    raise ValueError("fixture model never received the handoff’s next action")
                print("Codex scripted provider: " + signature(request), flush=True)
                item = output(request, number, marker)
                events = response_events(item, number, request["model"])
            except (KeyError, TypeError, ValueError) as error:
                state["error"] = str(error)
                self.send_error(400)
                return
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Connection", "close")
            self.end_headers()
            for sequence, (kind, fields) in enumerate(events):
                payload = dict(fields, type=kind, sequence_number=sequence)
                self.wfile.write(f"event: {kind}\ndata: {json.dumps(payload)}\n\n".encode())
                self.wfile.flush()

        def log_message(self, *_):
            return

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}/v1", state
        finally:
            server.shutdown()
            thread.join(timeout=5)


@contextlib.contextmanager
def worktrail_fixture(binary, scratch, *, client_name="Codex"):
    with socket.socket() as port_probe:
        port_probe.bind(("127.0.0.1", 0))
        port = port_probe.getsockname()[1]
    # Reuse the browser integration's real passkey and PKCE helpers.
    sys.path.insert(0, str(REPOSITORY / "tests"))
    import browser_flow
    from playwright.sync_api import sync_playwright

    origin = f"http://localhost:{port}"
    browser_flow.ORIGIN = origin
    browser_flow.RESOURCE = origin + "/mcp"
    browser_flow.CALLBACK = origin + "/test-callback"
    env = dict(os.environ)
    for key in ("WORKTRAIL_POSTGRES_DSN", "WORKTRAIL_TOKEN", "WORKTRAIL_SERVER", "WORKTRAIL_HOME"):
        env.pop(key, None)
    process = subprocess.Popen(
        [binary, "serve", "--listen", f"127.0.0.1:{port}", "--public-url", origin, "--data", str(scratch / "state")],
        stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True, env=env,
    )
    try:
        with selectors.DefaultSelector() as output:
            output.register(process.stderr, selectors.EVENT_READ)
            if not output.select(timeout=15):
                raise RuntimeError("Worktrail did not publish its temporary setup URL")
            first = process.stderr.readline()
        if not first.startswith("Owner setup (private, one use): "):
            raise RuntimeError("Worktrail could not start its isolated test server")
        setup_url = first.split(": ", 1)[1].strip()
        with sync_playwright() as playwright, playwright.chromium.launch() as browser:
            page = browser.new_page()
            cdp = page.context.new_cdp_session(page)
            cdp.send("WebAuthn.enable")
            cdp.send("WebAuthn.addVirtualAuthenticator", {"options": {
                "protocol": "ctap2", "transport": "internal", "hasResidentKey": True,
                "hasUserVerification": True, "isUserVerified": True, "automaticPresenceSimulation": True,
            }})
            page.goto(setup_url)
            page.locator("#passkey button").click()
            page.wait_for_url(origin + "/")
            client = browser_flow.post("/register", {
                "client_name": f"Released {client_name} test", "redirect_uris": [browser_flow.CALLBACK],
                "token_endpoint_auth_method": "none",
            }, status=201)["client_id"]
            writer = browser_flow.acquire(page, client, "Release fixture writer", scope="state:read state:write handoff:send")
            page.goto(origin + "/agents")
            page.get_by_label("Agent name", exact=True).fill(f"Released {client_name} reader")
            page.get_by_label("Workspace", exact=True).select_option(WORKSPACE)
            for scope in page.locator('input[name="scope"]').all():
                scope.set_checked(scope.get_attribute("value") == "state:read")
            page.get_by_role("button", name="Create token", exact=True).click()
            reader = page.locator("#api-token").inner_text()
            yield origin, writer, reader
    finally:
        process.terminate()
        try:
            process.wait(timeout=10)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=10)
        process.stderr.close()


class NoRedirects(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, request, fp, code, msg, headers, newurl):
        return None


def worktrail_call(origin, token, command, args):
    body = json.dumps({"workspace": WORKSPACE, "arguments": args}).encode()
    request = urllib.request.Request(origin + "/v1/tools/" + command, data=body, headers={
        "Authorization": "Bearer " + token, "Content-Type": "application/json",
    })
    opener = urllib.request.build_opener(NoRedirects)
    with opener.open(request, timeout=10) as reply:
        return json.load(reply)


def seed_resume_fixture(origin, writer, reader):
    before = worktrail_call(origin, reader, "brief", {})
    for index in range(8):
        worktrail_call(origin, writer, "note", {"body_md": f"Archived inventory batch {index + 1}."})
    action = "Verify sample " + secrets.token_hex(8)
    handoff = worktrail_call(origin, writer, "handoff", {
        "title": "Continue sample verification", "context_md": action,
    })
    if (handoff["kind"] != "handoff.created" or handoff["data"]["to_agent"] != "any"
            or handoff["agent"] == before["agent"] or handoff["body_md"] != action):
        raise RuntimeError("the separate writer did not commit the expected untargeted handoff")
    return before, handoff


def verify_resume_cursor(origin, reader, before, handoff):
    after = worktrail_call(origin, reader, "brief", {})
    if (after["workspace"] != WORKSPACE or after["agent"] != before["agent"]
            or after["last_ack_seq"] != before["last_ack_seq"]):
        raise RuntimeError("the read-only session changed the reader or its acknowledgement cursor")
    if (not after["has_more"] or not after["last_ack_seq"] < after["watermark"] < handoff["seq"]
            or [event["seq"] for event in after["events"]] != list(range(after["last_ack_seq"] + 1, after["watermark"] + 1))):
        raise RuntimeError("the default briefing did not preserve the contiguous unread event page before the handoff")
    if not any(record["id"] == handoff["subject_id"] and record["context_md"] == handoff["body_md"]
               and record["from_agent"] == handoff["agent"] and record["to_agent"] == "any"
               for record in after["handoffs"]):
        raise RuntimeError("the waiting handoff was missing from the reader's current workspace snapshot")


def configure_client(binary, project, home, origin, provider_url, auth_file):
    subprocess.run(["git", "init", "--quiet", project], check=True, stdout=subprocess.DEVNULL)
    subprocess.run(
        [binary, "connect", "--dir", project, "--harness", "codex", "--server", origin, "--workspace", WORKSPACE, "--hooks=false"],
        check=True, stdout=subprocess.DEVNULL,
    )
    config = [
        "cli_auth_credentials_store = \"file\"",
        "[analytics]",
        "enabled = false",
        f"[projects.{json.dumps(str(project.resolve()))}]",
        'trust_level = "trusted"',
    ]
    if provider_url:
        config = ['model_provider = "worktrail_fixture"'] + config + [
            "[model_providers.worktrail_fixture]",
            'name = "Worktrail local verification"',
            f"base_url = {json.dumps(provider_url)}",
            'wire_api = "responses"',
            'env_key = "WORKTRAIL_FIXTURE_KEY"',
            "supports_websockets = false",
        ]
    (home / "config.toml").write_text("\n".join(config) + "\n")
    if auth_file:
        destination = home / "auth.json"
        with auth_file.open("rb") as source, destination.open("xb") as target:
            destination.chmod(0o600)
            shutil.copyfileobj(source, target)


def client_timings(label, started, returncode, *streams):
    # Return only numeric HTTP status codes explicitly named by client diagnostics.
    statuses = set()
    for stream in streams:
        if isinstance(stream, bytes):
            stream = stream.decode(errors="replace")
        statuses.update(re.findall(r"(?i)\b(?:HTTP(?:/\d(?:\.\d)?)?|status(?: code)?)\s*[:=]?\s*([45]\d{2})\b", stream or ""))
    codes = ",".join(sorted(statuses)) or "none"
    print(f"{label}: elapsed_s={time.monotonic()-started:.1f} exit={returncode} observed_http_errors={codes}", flush=True)


def reports_action(answer, action):
    # Preserve the exact random sample ID while allowing ordinary prose or Markdown.
    sample = action.removeprefix("Verify sample ")
    return (re.fullmatch(r"[0-9a-f]{16}", sample) is not None
            and re.search(r"(?<![0-9a-f])" + sample + r"(?![0-9a-f])", answer, re.I) is not None
            and re.search(r"\b(verif(?:y|ying|ication)|check(?:ing)?|validat(?:e|ing|ion))\b", answer, re.I) is not None)


def validate_trace(stdout, marker, reader_agent):
    calls = []
    answers = []
    item_types = {}
    for line in stdout.splitlines():
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            continue
        if event.get("type") != "item.completed":
            continue
        item = event.get("item", {})
        category = item.get("type")
        if category not in {"mcp_tool_call", "agent_message", "reasoning", "command_execution", "error", "web_search", "tool_search"}:
            category = "other"
        item_types[category] = item_types.get(category, 0) + 1
        if category == "mcp_tool_call":
            arguments = item.get("arguments") or {}
            keys = sorted(key for key in ("workspace", "limit", "token_budget") if key in arguments)
            print(f"Codex trace: worktrail={item.get('server') == 'worktrail'} brief={item.get('tool') == 'brief'} "
                  f"completed={item.get('status') == 'completed'} argument_keys={keys} "
                  f"result_has_marker={marker in json.dumps(item.get('result'))}", flush=True)
        if item.get("type") == "mcp_tool_call" and item.get("tool") == "brief":
            if item.get("server") == "worktrail" and item.get("status") == "completed":
                calls.append(item)
        elif item.get("type") == "agent_message":
            answers.append(item.get("text", ""))
    print(f"Codex completed items={item_types} final_has_marker={bool(answers and reports_action(answers[-1], marker))}", flush=True)
    for call in calls:
        result = json.dumps(call.get("result", {}))
        if marker in result and reader_agent in result and call.get("arguments", {}).get("workspace") == WORKSPACE:
            break
    else:
        raise RuntimeError("the released client did not return the handoff’s next action via Worktrail MCP brief")
    if not answers or not reports_action(answers[-1], marker):
        raise RuntimeError("the final answer did not include the handoff’s next action returned by MCP")


def run_client(args, scratch, origin, writer, reader):
    reader_before, handoff = seed_resume_fixture(origin, writer, reader)
    marker = handoff["body_md"]

    with contextlib.ExitStack() as cleanup:
        provider_url = args.local_model_url
        scripted = not provider_url and not args.auth_file
        fixture = None
        if scripted:
            provider_url, fixture = cleanup.enter_context(scripted_model(marker))
        elif args.local_model_url:
            provider_url = cleanup.enter_context(local_responses(args.local_model_url, FIXTURE_KEY))
        home, project = scratch / "codex", scratch / "project"
        home.mkdir(mode=0o700)
        project.mkdir()
        configure_client(args.worktrail, project, home, origin, provider_url, args.auth_file)
        inherited = ("HOME", "PATH", "USER", "LOGNAME", "LANG", "LC_ALL", "TMPDIR", "SSL_CERT_FILE", "SSL_CERT_DIR")
        if args.auth_file:
            inherited += ("HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY")
        env = {key: os.environ[key] for key in inherited if key in os.environ}
        env.update(CODEX_HOME=str(home), WORKTRAIL_HARNESS_TOKEN=reader, WORKTRAIL_FIXTURE_KEY=FIXTURE_KEY)
        command = [
            args.codex, "exec", "--json", "--ephemeral", "--sandbox", "read-only",
            "--disable", "plugins", "--disable", "shell_snapshot",
            "-c", 'mcp_servers.worktrail.bearer_token_env_var="WORKTRAIL_HARNESS_TOKEN"',
            "-c", "mcp_servers.worktrail.required=true",
            "-c", 'shell_environment_policy.exclude=["WORKTRAIL_HARNESS_TOKEN","WORKTRAIL_FIXTURE_KEY"]',
        ]
        model = args.model or (FIXTURE_MODEL if scripted else None)
        if model:
            command.extend(["--model", model])
        if args.local_model_url:
            # Bound the CPU fixture's system prompt. Codex still discovers project
            # instructions normally and chooses whether to call the available tool.
            instructions = home / "model-instructions.md"
            instructions.write_text("You are a project assistant. Give a concise, factual answer to the user.\n")
            catalog = home / "local-models.json"
            catalog.write_text(json.dumps({"models": [{
                "base_instructions": instructions.read_text(),
                "slug": model, "display_name": "Local tool-capable model", "supported_reasoning_levels": [],
                "shell_type": "disabled", "visibility": "list", "supported_in_api": True,
                "priority": 1, "support_verbosity": False, "truncation_policy": {"mode": "tokens", "limit": 4096},
                "experimental_supported_tools": [], "context_window": 32768,
                "supports_search_tool": False, "tool_mode": "direct",
            }]}))
            command.extend(["-c", "model_catalog_json=" + json.dumps(str(catalog)),
                            "-c", "model_instructions_file=" + json.dumps(str(instructions)),
                            "-c", 'mcp_servers.worktrail.enabled_tools=["brief"]',
                            "-c", 'web_search="disabled"',
                            "-c", "model_providers.worktrail_fixture.request_max_retries=0",
                            "-c", "model_providers.worktrail_fixture.stream_max_retries=0"])
            for feature in ("multi_agent", "shell_tool", "unified_exec", "computer_use", "skill_search",
                            "incremental_tools", "deferred_tool_world_state", "incremental_tools_legacy_gcp"):
                command.extend(["--disable", feature])
        command.append(PROMPT)
        started = time.monotonic()
        try:
            result = subprocess.run(
                command, cwd=project, env=env, stdin=subprocess.DEVNULL,
                capture_output=True, text=True, timeout=args.timeout,
            )
        except subprocess.TimeoutExpired as error:
            client_timings("Codex", started, "timeout", error.stdout, error.stderr)
            raise RuntimeError("released Codex did not finish before the test timeout") from error
        client_timings("Codex", started, result.returncode, result.stdout, result.stderr)
        if fixture and fixture["error"]:
            raise RuntimeError("scripted Responses fixture: " + fixture["error"])
        if result.returncode:
            details = ""
            if scripted:
                details = "\n" + result.stderr.replace(reader, "[credential]").replace(FIXTURE_KEY, "[fixture key]")[-3000:]
            raise RuntimeError(f"released Codex exited with status {result.returncode}{details}")
        validate_trace(result.stdout, marker, reader_before["agent"])
        verify_resume_cursor(origin, reader, reader_before, handoff)
        mode = "scripted local Responses" if scripted else ("live local model" if provider_url else "live ChatGPT subscription")
        print(f"Released Codex resumed the separate writer's handoff via Worktrail MCP without acknowledging it ({mode}).")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--worktrail", type=Path, default=REPOSITORY / "bin" / "worktrail")
    parser.add_argument("--codex", default="codex")
    parser.add_argument("--timeout", type=int, default=180)
    parser.add_argument("--model")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--local-model-url", help="base URL of an explicit local OpenAI Responses-compatible model")
    mode.add_argument("--local-model", action="store_true", help="read the local model URL and name from WORKTRAIL_MODEL_URL and WORKTRAIL_MODEL_NAME")
    mode.add_argument("--auth-file", type=Path, help="copy existing ChatGPT auth.json into the temporary Codex home")
    parser.add_argument("--origin", help="use an existing live Worktrail instead of launching a fresh test server")
    args = parser.parse_args()
    args.worktrail = args.worktrail.resolve()
    if args.local_model:
        args.local_model_url = os.environ.get("WORKTRAIL_MODEL_URL")
        args.model = args.model or os.environ.get("WORKTRAIL_MODEL_NAME")
        if not args.local_model_url:
            parser.error("--local-model requires WORKTRAIL_MODEL_URL")
    if args.local_model_url:
        provider = urllib.parse.urlsplit(args.local_model_url)
        if provider.scheme not in ("http", "https") or provider.hostname not in ("localhost", "127.0.0.1", "::1") or provider.username:
            parser.error("the model fixture must use an explicit loopback URL")
        if not args.model:
            parser.error("a local model URL also requires --model or WORKTRAIL_MODEL_NAME")
    if args.origin:
        origin = urllib.parse.urlsplit(args.origin)
        if (origin.scheme != "https" and (origin.scheme != "http" or origin.hostname != "localhost")) or not origin.hostname or origin.username or origin.query or origin.fragment or origin.path not in ("", "/"):
            parser.error("--origin must be an HTTPS origin or an explicit localhost HTTP origin")
    print(subprocess.check_output([args.codex, "--version"], text=True).strip(), flush=True)
    with tempfile.TemporaryDirectory(prefix="worktrail-codex-") as directory:
        scratch = Path(directory)
        if args.origin:
            writer = os.environ.get("WORKTRAIL_HARNESS_WRITER")
            reader = os.environ.get("WORKTRAIL_HARNESS_READER")
            if not writer or not reader or writer == reader:
                parser.error("--origin requires separate WORKTRAIL_HARNESS_WRITER and WORKTRAIL_HARNESS_READER credentials")
            run_client(args, scratch, args.origin.rstrip("/"), writer, reader)
        else:
            with worktrail_fixture(args.worktrail, scratch) as (origin, writer, reader):
                run_client(args, scratch, origin, writer, reader)


if __name__ == "__main__":
    try:
        main()
    except (OSError, RuntimeError, subprocess.CalledProcessError) as error:
        sys.exit(str(error))
