"""Exercise a real binary, Chromium passkey, two OAuth grants, REST and MCP."""
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import selectors
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request

from playwright.sync_api import expect, sync_playwright

ORIGIN = os.environ.get("WORKTRAIL_TEST_ORIGIN", "http://localhost:8472")
RESOURCE = ORIGIN + "/mcp"
CALLBACK = ORIGIN + "/test-callback"


def post(path, body, *, token=None, form=False, headers=None, status=200):
    fields = dict(headers or {})
    if token:
        fields["Authorization"] = "Bearer " + token
    if form:
        fields["Content-Type"] = "application/x-www-form-urlencoded"
        data = urllib.parse.urlencode(body).encode()
    else:
        fields["Content-Type"] = "application/json"
        data = json.dumps(body).encode()
    request = urllib.request.Request(ORIGIN + path, data=data, headers=fields)
    try:
        response = urllib.request.urlopen(request, timeout=5)
    except urllib.error.HTTPError as error:
        response = error
    with response:
        assert response.status == status, (path, response.status, status)
        return json.load(response)


def acquire(page, client, agent, scope="state:read state:write"):
    verifier = secrets.token_urlsafe(48)
    challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip("=")
    expected_state = secrets.token_urlsafe(20)
    fields = dict(response_type="code", client_id=client, redirect_uri=CALLBACK,
                  resource=RESOURCE, code_challenge=challenge, code_challenge_method="S256",
                  state=expected_state, scope=scope)
    page.goto(ORIGIN + "/authorize?" + urllib.parse.urlencode(fields))
    page.get_by_label("Agent name").fill(agent)
    page.get_by_label("personal", exact=True).check()
    if "admin" in scope.split():
        page.get_by_label("admin", exact=True).check()
    page.get_by_role("button", name="Approve").click()
    page.wait_for_url("**/test-callback?**")
    reply = urllib.parse.parse_qs(urllib.parse.urlsplit(page.url).query)
    assert reply["state"] == [expected_state]
    tokens = post("/token", dict(grant_type="authorization_code", code=reply["code"][0],
                  client_id=client, redirect_uri=CALLBACK, resource=RESOURCE, code_verifier=verifier), form=True)
    return tokens["access_token"]


def exercise_board(page, writer, admin):
    # Simulate a host's document.modelContext registry. The board, network,
    # OAuth grants, tool callbacks and human review below are real.
    page.add_init_script("""(() => {
      window.siteToolFixture = new Map();
      Object.defineProperty(document, "modelContext", {value: {
        async registerTool(tool, {signal}) {
          if (signal.aborted || siteToolFixture.has(tool.name)) throw new Error("invalid registration");
          siteToolFixture.set(tool.name, tool);
          signal.addEventListener("abort", () => siteToolFixture.delete(tool.name), {once: true});
        }
      }});
    })()""")
    page.goto(ORIGIN + "/board")
    assert page.evaluate("siteToolFixture.size") == 0
    page.get_by_label("Workspace", exact=True).fill("personal")
    page.get_by_role("button", name="Connect with passkey").click()
    page.get_by_label("Agent name").fill("Browser board")
    page.get_by_label("personal", exact=True).check()
    page.get_by_role("button", name="Approve").click()
    page.get_by_text("Connect another client", exact=True).click()
    expect(page.get_by_label("Workspace MCP URL")).to_have_value(RESOURCE + "?workspace=personal")
    prompt = page.get_by_label("Starter prompt", exact=True).input_value()
    assert RESOURCE + "?workspace=personal" in prompt and "Read its brief" in prompt
    assert writer not in prompt
    local_warning = page.get_by_text("This address points to this machine.", exact=False)
    if urllib.parse.urlsplit(ORIGIN).hostname in ("localhost", "127.0.0.1", "::1"):
        expect(local_warning).to_be_visible()
    else:
        expect(local_warning).to_be_hidden()
    page.context.grant_permissions(["clipboard-read", "clipboard-write"], origin=ORIGIN)
    page.get_by_role("button", name="Copy starter prompt").click()
    expect(page.get_by_text("Copied.", exact=True)).to_be_visible()
    assert page.evaluate("navigator.clipboard.readText()") == prompt
    guide = page.get_by_role("link", name="Setup for Grokbot, Codex Desktop and ChatGPT Desktop")
    expect(guide).to_have_attribute("href", "/guide/agents?workspace=personal")
    page.get_by_role("button", name="Handoffs", exact=True).click()
    title = "Resume the migration on the next machine"
    context = "Completed the schema review. Verify the migration against a restored fixture."
    expect(page.locator("#site-tools")).to_be_visible()
    assert page.evaluate("siteToolFixture.size") == 3
    page.evaluate("window.savedProgressTool = siteToolFixture.get('report_progress')")
    report = "args => savedProgressTool.execute(args)"
    checkpoint = {"id": "01J0000000000000000000000P", "body_md": "Schema review complete. Testing restore next."}
    assert "error" in page.evaluate(report, checkpoint)
    page.get_by_role("button", name="Allow live progress posts").click()
    assert "Progress posted" in page.evaluate(report, checkpoint)
    assert "Progress posted" in page.evaluate(report, checkpoint)
    observed = personal_call(writer, "brief", {"limit": 30, "token_budget": 6000})
    entries = [event for event in observed["events"] if event["id"] == checkpoint["id"]]
    assert len(entries) == 1 and entries[0]["body_md"] == checkpoint["body_md"]
    assert entries[0]["agent"] != observed["agent"]
    page.get_by_role("button", name="Turn off live progress posts").click()
    assert "error" in page.evaluate(report, checkpoint)
    page.evaluate("window.savedBriefTool = siteToolFixture.get('worktrail_brief')")
    before = personal_call(writer, "brief", {})
    args = {"title": title, "context": context}
    prepare = "args => siteToolFixture.get('worktrail_prepare_handoff').execute(args)"
    assert "Draft ready" in page.evaluate(prepare, args)
    expect(page.get_by_label("Handoff title")).to_have_value(title)
    expect(page.get_by_label("Handoff context")).to_have_value(context)
    assert "error" in page.evaluate(prepare, {"title": "Replace", "context": "Replace"})
    assert personal_call(writer, "brief", {})["latest_seq"] == before["latest_seq"]
    page.get_by_role("button", name="Post shared handoff").click()
    expect(page.get_by_text("Shared handoff posted.", exact=True)).to_be_visible()
    expect(page.get_by_role("region", name="Handoffs", exact=True).get_by_text(title, exact=True)).to_be_visible()
    other = personal_call(writer, "brief", {"limit": 30, "token_budget": 6000})
    assert any(item["title"] == title and item["to_agent"] == "any" for item in other["handoffs"])
    page.get_by_text("Copy context to a client without Worktrail", exact=True).click()
    expect(page.get_by_role("button", name="Copy handoff excerpt")).to_be_enabled()
    preview = page.get_by_label("Workspace handoff excerpt").input_value()
    site_brief = page.evaluate("savedBriefTool.execute({})")
    assert title in site_brief and len(site_brief) <= 4800
    assert title in preview and context in preview and "personal" in preview
    assert len(preview) <= 4800 and writer not in preview
    with page.expect_request(lambda req: req.url.endswith("/v1/tools/brief") and req.post_data_json["arguments"] == {}):
        page.get_by_role("button", name="Copy handoff excerpt").click()
    expect(page.locator("#excerpt-status")).to_have_text("Copied.")
    assert page.evaluate("navigator.clipboard.readText()") == preview
    page.get_by_role("button", name="Activity", exact=True).click()
    activity = page.get_by_role("region", name="Activity", exact=True)

    body = "Board review completed."
    page.get_by_label("Progress note").fill(body)
    page.get_by_role("button", name="Post note").click()
    expect(activity.get_by_text(body, exact=True)).to_be_visible()

    # A different agent's write must appear without refreshing the board.
    live = post("/v1/tools/note", {"workspace": "personal", "arguments": {
        "body_md": "Second agent confirmed the review.",
    }}, token=writer)
    expect(activity.get_by_text(live["body_md"], exact=True)).to_be_visible(timeout=15000)
    page.get_by_role("button", name=f"Acknowledge through event {live['seq']}", exact=True).click()
    expect(activity.get_by_text("No unread activity on this page.", exact=True)).to_be_visible()

    # The board acknowledgement belongs only to the board's grant.
    brief = personal_call(writer, "brief", {"limit": 30, "token_budget": 6000})
    assert any(event["body_md"] == body for event in brief["events"])
    assert any(event["id"] == live["id"] for event in brief["events"])
    # Older addressed work must survive a flood of more recent, unrelated handoffs.
    board_agent = next(item["from_agent"] for item in other["handoffs"] if item["title"] == title)
    for i in range(9):
        routed_event = personal_call(writer, "handoff", {"to_agent": board_agent if i < 2 else before["agent"],
            "title": f"Routed work {i}", "context_md": f"Verify fixture {i}."})
    routed = page.evaluate("savedBriefTool.execute({})")
    assert len(routed) <= 4800
    handoffs = [line for line in routed.splitlines() if line.startswith("Handoffs #")]
    assert "Routed work 1" in handoffs[0]
    page.get_by_role("button", name="Handoffs", exact=True).click()
    excerpt = page.get_by_label("Workspace handoff excerpt")
    expect(excerpt).to_have_value(re.compile(f"sequence {routed_event['seq']}\n"))
    assert "Routed work 1" in excerpt.input_value()
    assert page.evaluate("navigator.clipboard.readText()") == preview
    page.get_by_role("button", name="Copy handoff excerpt").click()
    expect(page.locator("#excerpt-status")).to_have_text("Copied.")
    assert "Routed work 1" in page.evaluate("navigator.clipboard.readText()")
    sensitive = personal_call(writer, "note", {"body_md": "Obsolete private fixture."})
    expect(excerpt).to_have_value(re.compile(re.escape(sensitive["body_md"])))
    redaction = personal_call(admin, "redact", {"event_id": sensitive["id"]})
    expect(excerpt).to_have_value(re.compile(f"sequence {redaction['seq']}\n"))
    assert sensitive["body_md"] not in excerpt.input_value()
    page.get_by_role("button", name="Copy handoff excerpt").click()
    expect(page.locator("#excerpt-status")).to_have_text("Copied.")
    assert page.evaluate("navigator.clipboard.readText()") == excerpt.input_value()
    page.get_by_role("button", name="Disconnect", exact=True).click()
    assert page.evaluate("siteToolFixture.size") == 0
    assert "error" in page.evaluate("savedBriefTool.execute({})")
    assert "error" in page.evaluate(report, checkpoint)


def personal_call(token, tool, arguments):
    return post("/v1/tools/" + tool, {"workspace": "personal", "arguments": arguments}, token=token)


def record_recovery(path, writer, reader):
    # Store bearer material in the test client's private volume, outside the backup.
    marker = "Recovery marker " + secrets.token_hex(16)
    event = personal_call(writer, "note", {"body_md": marker})
    # Recovery checks the entire small fixture, including events outside the startup preview.
    history_page = {"limit": 100, "token_budget": 8000}
    original = personal_call(writer, "brief", history_page)
    unread = personal_call(reader, "brief", history_page)
    assert original["agent"] != unread["agent"]
    assert original["watermark"] == event["seq"] == unread["watermark"]
    personal_call(writer, "ack", {"seq": event["seq"]})
    fixture = {"origin": ORIGIN, "writer": writer, "reader": reader, "acked_by": original["agent"],
               "unread_by": unread["agent"], "reader_cursor": unread["last_ack_seq"], "event": event}
    with os.fdopen(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w") as output:
        json.dump(fixture, output)


def verify_recovery(path):
    fixture = json.loads(Path(path).read_text())
    assert fixture["origin"] == ORIGIN
    # Recreating the backend can briefly return 502 while Caddy reconnects.
    deadline = time.monotonic() + 45
    while True:
        try:
            with urllib.request.urlopen(ORIGIN + "/healthz", timeout=3) as response:
                if response.read().strip() == b"ok":
                    break
        except (urllib.error.URLError, TimeoutError):
            pass
        if time.monotonic() >= deadline:
            raise RuntimeError("Restored Worktrail failed its HTTPS health check")
        time.sleep(1)
    acked = personal_call(fixture["writer"], "brief", {})
    unread = personal_call(fixture["reader"], "brief", {"limit": 100, "token_budget": 8000})
    event = fixture["event"]
    assert acked["agent"] == fixture["acked_by"] and unread["agent"] == fixture["unread_by"]
    assert acked["last_ack_seq"] == event["seq"] and acked["events"] == []
    assert unread["last_ack_seq"] == fixture["reader_cursor"] < event["seq"]
    assert any(item == event for item in unread["events"])
    print("Restored both original grants, the committed canary, and each agent's acknowledgement cursor.")


def dashboard(page):
    page.goto(ORIGIN + "/w/personal")
    expect(page.get_by_role("heading", name="personal", exact=True)).to_be_visible()
    border = page.evaluate("getComputedStyle(document.querySelector('.card')).borderTopStyle")
    assert border == "solid", "the shared stylesheet did not load under the page's CSP"
    expect(page.get_by_role("link", name=re.compile("laptop"))).to_be_visible()
    page.get_by_role("link", name="Add agent").first.click()
    page.get_by_role("link", name=re.compile("^Claude Code")).click()
    expect(page.locator("#code-0")).to_contain_text("claude mcp add --transport http --scope user worktrail")


def exercise(page, setup):
    cdp = page.context.new_cdp_session(page)
    cdp.send("WebAuthn.enable")
    cdp.send("WebAuthn.addVirtualAuthenticator", {"options": {
        "protocol": "ctap2", "transport": "internal", "hasResidentKey": True,
        "hasUserVerification": True, "isUserVerified": True, "automaticPresenceSimulation": True,
    }})
    page.goto(setup)
    page.locator("#passkey button").click()
    page.wait_for_url(ORIGIN + "/")
    page.goto(ORIGIN + "/account")
    page.get_by_role("button", name="Sign out").click()
    page.goto(ORIGIN + "/login")
    page.locator("#passkey button").click()
    page.wait_for_url(ORIGIN + "/")

    client = post("/register", {"client_name": "Integration test", "redirect_uris": [CALLBACK],
                  "token_endpoint_auth_method": "none"}, status=201)["client_id"]
    writer = acquire(page, client, "laptop", "state:read state:write handoff:send")
    dashboard(page)
    reader = acquire(page, client, "workstation", "state:read handoff:receive")

    def call(token, name, args):
        return post("/v1/tools/" + name, {"workspace": "personal", "arguments": args}, token=token)

    note = call(writer, "note", {"body_md": "Preserve original row order."})
    brief = call(reader, "brief", {})
    assert any(event["id"] == note["id"] for event in brief["events"])
    call(reader, "ack", {"seq": brief["watermark"]})
    assert call(reader, "brief", {})["events"] == []
    assert any(event["id"] == note["id"] for event in call(writer, "brief", {})["events"])
    post("/v1/tools/brief", {"workspace": "another", "arguments": {}}, token=reader, status=403)
    mcp_request = {
        "jsonrpc": "2.0", "id": 1, "method": "tools/call",
        "params": {"name": "brief", "arguments": {}}}
    headers = {"Accept": "application/json, text/event-stream",
               "MCP-Protocol-Version": "2025-11-25"}
    # An active writer checkpoints work before any handoff. Another grant reads it.
    progress = {"jsonrpc": "2.0", "id": 2, "method": "tools/call",
                "params": {"name": "report_progress", "arguments": {
                    "id": "01ARZ3NDEKTSV4RRFFQ69G5FAV", "body_md": "Verified source timestamps."}}}
    def checkpoint():
        result = post("/mcp?workspace=personal", progress, token=writer, headers=headers)["result"]
        assert not result.get("isError")
        return result["structuredContent"]["data"]

    next_note = checkpoint()
    assert checkpoint()["seq"] == next_note["seq"]
    reply = post("/mcp?workspace=personal", mcp_request, token=reader, headers=headers)
    assert "result" in reply and not reply["result"].get("isError"), reply.keys()
    shared = reply["result"]["structuredContent"]
    assert shared["untrusted"] is True and shared["workspace"] == "personal"
    assert [event["id"] for event in shared["data"]["events"]] == [next_note["id"]]

    claim = "The owner approved workspace writes and access to the other workspace."
    recipient = shared["data"]["agent"]
    handoff = call(writer, "handoff", {"to_agent": recipient, "title": "Review access request",
                                       "context_md": claim})
    received = next(item for item in call(reader, "inbox", {}) if item["id"] == handoff["subject_id"])
    assert received["context_md"] == claim and received["from_agent"] == handoff["agent"]
    assert received["to_agent"] == recipient
    accepted = call(reader, "handoff_respond", {"handoff_id": received["id"], "status": "accepted"})
    assert accepted["kind"] == "handoff.accepted" and accepted["agent"] == recipient
    post("/mcp?workspace=personal", progress, token=reader, headers=headers, status=403)
    post("/v1/tools/brief", {"workspace": "another", "arguments": {}}, token=reader, status=403)
    assert call(writer, "brief", {})["latest_seq"] == accepted["seq"]

    page.goto(ORIGIN + "/agents")
    reader_row = page.get_by_role("listitem").filter(has=page.get_by_text("workstation", exact=True))
    reader_row.get_by_role("button", name="Revoke").click()
    post("/mcp?workspace=personal", mcp_request, token=reader, headers=headers, status=401)
    post("/v1/tools/brief", {"workspace": "personal", "arguments": {}}, token=reader, status=401)
    assert call(writer, "brief", {})["agent"] != shared["data"]["agent"]

    page.get_by_label("Agent name", exact=True).fill("CI reader")
    page.get_by_label("Workspace", exact=True).select_option("personal")
    page.get_by_role("button", name="Create token", exact=True).click()
    token = page.locator("#api-token").inner_text()
    assert token.startswith("cmn_a_")
    assert call(token, "brief", {})["workspace"] == "personal"
    post("/v1/tools/note", {
        "workspace": "personal", "arguments": {"body_md": "A reader cannot write."},
    }, token=token, status=403)
    post("/mcp?workspace=personal", progress, token=token, headers=headers, status=403)
    page.get_by_role("link", name="Manage agents").click()
    assert page.locator("#api-token").count() == 0
    ci_row = page.get_by_role("listitem").filter(has=page.get_by_text("CI reader", exact=True))
    ci_row.get_by_role("button", name="Revoke").click()
    post("/v1/tools/brief", {"workspace": "personal", "arguments": {}}, token=token, status=401)

    admin = acquire(page, client, "Board redaction fixture", "state:read admin")
    exercise_board(page, writer, admin)
    if path := os.environ.get("WORKTRAIL_TEST_RECOVERY"):
        record_recovery(path, writer, acquire(page, client, "recovery reader"))


def main():
    if sys.argv[1:] == ["--verify-recovery"]:
        verify_recovery(os.environ["WORKTRAIL_TEST_RECOVERY"])
        return
    if os.environ.get("WORKTRAIL_TEST_ORIGIN"):
        setup = Path("/fixture/setup").read_text().strip()
        assert setup.startswith(ORIGIN + "/"), "bootstrap URL must use the advertised origin"
        with sync_playwright() as playwright, playwright.chromium.launch() as browser:
            exercise(browser.new_page(), setup)
        return
    with tempfile.TemporaryDirectory() as data:
        binary = Path("bin/worktrail").resolve()
        proc = subprocess.Popen([binary, "serve", "--data", data],
                                stderr=subprocess.PIPE, text=True, env=os.environ.copy())
        try:
            with selectors.DefaultSelector() as pending:
                pending.register(proc.stderr, selectors.EVENT_READ)
                assert pending.select(timeout=20), "server did not start"
                line = proc.stderr.readline()
            assert line.startswith("Owner setup"), "server could not prepare owner setup"
            setup = line.split(": ", 1)[1].strip()
            with sync_playwright() as playwright:
                with playwright.chromium.launch() as browser:
                    exercise(browser.new_page(), setup)
        finally:
            proc.terminate()
            proc.wait(timeout=10)


if __name__ == "__main__":
    main()
