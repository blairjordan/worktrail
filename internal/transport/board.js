"use strict";

const byID = (id) => document.getElementById(id);
const controls = {
  connect: byID("connect"),
  connectToken: byID("connect-token"),
  workspace: byID("workspace"),
  token: byID("token"),
  status: byID("status"),
  disconnect: byID("disconnect"),
  panel: byID("workspace-data"),
  title: byID("workspace-title"),
  sequence: byID("sequence"),
  views: byID("views"),
  records: byID("records"),
  activityActions: byID("activity-actions"),
  ack: byID("ack"),
  note: byID("note"),
  noteText: byID("note-text"),
  actionStatus: byID("action-status"),
};
const oauthStorageKey = "worktrail-board-pkce";
const oauthScopes = "state:read state:write";
let session;
let view = "tasks";

function node(tag, value, className = "") {
  const element = document.createElement(tag);
  if (className) element.className = className;
  element.textContent = value;
  return element;
}

function render() {
  if (!session?.brief) return;
  const brief = session.brief;
  const title = view.charAt(0).toUpperCase() + view.slice(1);
  const records = (view === "activity" ? brief.events : brief[view]) || [];
  controls.title.textContent = session.workspace;
  controls.sequence.textContent = "Workspace sequence " + (brief.latest_seq ?? brief.watermark);
  controls.records.setAttribute("aria-label", title);
  controls.records.replaceChildren();
  if (view !== "activity" && brief.snapshot_truncated) {
    controls.records.append(node("p", "The workspace snapshot has more records than this view can display.", "empty"));
  }
  for (const record of records) controls.records.append(renderRecord(record));
  if (!records.length) {
    const empty = view === "activity" ? "No unread activity on this page." : "No " + view + " available.";
    controls.records.append(node("p", empty, "empty"));
  }
  controls.activityActions.hidden = view !== "activity";
  controls.ack.hidden = !(brief.watermark > brief.last_ack_seq);
  controls.ack.textContent = "Acknowledge through event " + brief.watermark;
  controls.panel.hidden = false;
}

function renderRecord(record) {
  const card = node("article", "", "record");
  const author = record.agent || record.from_agent || "Unknown author";
  const heading = record.title || record.kind || "Workspace record";
  const metadata = [author];
  if (record.seq != null) metadata.push("event " + record.seq);
  if (record.status || record.state) metadata.push(record.status || record.state);
  if (record.owner_agent) metadata.push("owned by " + record.owner_agent);
  if (record.lease_until) metadata.push("lease through " + record.lease_until);
  if (record.to_agent) metadata.push("to " + record.to_agent);
  card.append(node("h3", heading), node("p", metadata.join(" · "), "meta"));
  if (record.redacted_at) {
    card.append(node("p", "Shared content redacted."));
    return card;
  }
  const body = record.body_md || record.rationale || record.context_md;
  if (body) card.append(node("p", body));
  if (record.result_md) card.append(node("p", record.result_md));
  if (record.truncated) card.append(node("p", "This event is shown as an excerpt.", "meta"));
  return card;
}

function disconnect(message = "") {
  if (session) {
    session.controller.abort();
    clearTimeout(session.refreshTimer);
  }
  session = undefined;
  controls.panel.hidden = true;
  controls.records.replaceChildren();
  controls.title.textContent = "";
  controls.sequence.textContent = "";
  controls.noteText.value = "";
  controls.actionStatus.textContent = "";
  controls.disconnect.hidden = true;
  controls.status.textContent = message;
}

async function expectJSON(response, fallback) {
  const result = await response.json().catch(() => ({}));
  if (!response.ok) {
    const message = typeof result.error === "string" ? result.error : fallback;
    const error = new Error(message);
    error.status = response.status;
    throw error;
  }
  return result;
}

async function call(current, name, args) {
  const response = await fetch("/v1/tools/" + name, {
    method: "POST",
    headers: {Authorization: "Bearer " + current.token, "Content-Type": "application/json"},
    body: JSON.stringify({workspace: current.workspace, arguments: args}),
    signal: current.controller.signal,
  });
  return expectJSON(response, "Workspace request failed.");
}

async function refresh(current) {
  const brief = await call(current, "brief", {limit: 30, token_budget: 6000});
  if (session !== current) return;
  if (!current.brief || (brief.latest_seq >= current.brief.latest_seq && brief.last_ack_seq >= current.brief.last_ack_seq)) {
    current.brief = brief;
    render();
  }
}

function scheduleRefresh(current) {
  if (current.refreshTimer || session !== current) return;
  current.refreshTimer = setTimeout(async () => {
    current.refreshTimer = undefined;
    try {
      await refresh(current);
    } catch (error) {
      if (session === current) {
        if (error.status === 401 || error.status === 403) disconnect("Workspace access ended. Connect again.");
        else controls.status.textContent = "The workspace snapshot could not be refreshed.";
      }
    }
  }, 160);
}

function eventID(frame) {
  const line = frame.split("\n").find((item) => item.startsWith("id: "));
  return line?.slice(4);
}

async function stream(current) {
  const params = new URLSearchParams({workspace: current.workspace});
  const response = await fetch("/v1/events?" + params, {
    headers: {
      Accept: "text/event-stream",
      Authorization: "Bearer " + current.token,
      "Last-Event-ID": current.cursor,
    },
    signal: current.controller.signal,
  });
  if (!response.ok) await expectJSON(response, "Activity stream failed.");
  if (!response.body) throw new Error("Activity stream failed.");
  if (session !== current) return;
  controls.status.textContent = "Connected as " + current.brief.agent + ".";
  const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
  let pending = "";
  try {
    for (;;) {
      const {value, done} = await reader.read();
      if (done) return;
      pending += value;
      let boundary;
      while ((boundary = pending.indexOf("\n\n")) !== -1) {
        const frame = pending.slice(0, boundary);
        pending = pending.slice(boundary + 2);
        const id = eventID(frame);
        if (id) {
          current.cursor = id;
          scheduleRefresh(current);
        }
      }
    }
  } finally {
    reader.releaseLock();
  }
}

async function reconnect(current) {
  let delay = 500;
  while (session === current) {
    try {
      await stream(current);
    } catch (error) {
      if (session !== current) return;
      if (error.status === 401 || error.status === 403) {
        disconnect("Workspace access ended. Connect again.");
        return;
      }
    }
    if (session !== current) return;
    controls.status.textContent = "Reconnecting to live activity…";
    await new Promise((resolve) => setTimeout(resolve, delay));
    delay = Math.min(delay * 2, 8000);
  }
}

async function connect(workspace, token) {
  disconnect("Connecting…");
  const current = {workspace, token, controller: new AbortController()};
  session = current;
  controls.disconnect.hidden = false;
  try {
    await refresh(current);
    if (session !== current) return;
    current.cursor = String(current.brief.latest_seq ?? current.brief.watermark ?? 0);
    void reconnect(current);
  } catch (error) {
    if (session === current) disconnect(error.message || "Could not connect to the workspace.");
  }
}

function base64url(bytes) {
  return btoa(String.fromCharCode(...bytes)).replaceAll("+", "-").replaceAll("/", "_").replace(/=+$/, "");
}

function randomSecret() {
  return base64url(crypto.getRandomValues(new Uint8Array(32)));
}

async function passkey(workspace) {
  if (!crypto.subtle) throw new Error("Passkey connection requires a secure origin.");
  const verifier = randomSecret();
  const state = randomSecret();
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(verifier));
  const challenge = base64url(new Uint8Array(digest));
  const redirectURI = location.origin + "/board";
  const metadataResponse = await fetch("/.well-known/oauth-protected-resource/mcp");
  const metadata = await expectJSON(metadataResponse, "Could not load authorization settings.");
  const resource = new URL(metadata.resource);
  const issuer = metadata.authorization_servers?.[0];
  if (resource.origin !== location.origin || resource.pathname !== "/mcp" || new URL(issuer).origin !== location.origin) {
    throw new Error("The board must use the configured server origin.");
  }
  const response = await fetch("/register", {
    method: "POST",
    headers: {"Content-Type": "application/json"},
    body: JSON.stringify({
      client_name: "Worktrail board",
      redirect_uris: [redirectURI],
      token_endpoint_auth_method: "none",
      grant_types: ["authorization_code"],
      response_types: ["code"],
      scope: oauthScopes,
    }),
  });
  const {client_id: clientID} = await expectJSON(response, "Could not register the board connection.");
  if (!clientID) throw new Error("Could not register the board connection.");
  sessionStorage.setItem(oauthStorageKey, JSON.stringify({workspace, verifier, state, clientID, redirectURI, resource: metadata.resource, issuer, created: Date.now()}));
  const params = new URLSearchParams({
    response_type: "code",
    client_id: clientID,
    redirect_uri: redirectURI,
    code_challenge: challenge,
    code_challenge_method: "S256",
    scope: oauthScopes,
    resource: metadata.resource,
    agent_name: "Worktrail board",
    state,
    workspace,
  });
  location.assign("/authorize?" + params);
}

async function finishPasskey() {
  const params = new URLSearchParams(location.search);
  if (!params.has("code") && !params.has("error")) return;
  history.replaceState(null, "", "/board");
  const saved = sessionStorage.getItem(oauthStorageKey);
  sessionStorage.removeItem(oauthStorageKey);
  const pending = saved && JSON.parse(saved);
  if (!pending || pending.state !== params.get("state") || pending.issuer !== params.get("iss") || Date.now() - pending.created > 10 * 60 * 1000) {
    throw new Error("The passkey connection has expired. Connect again.");
  }
  if (params.has("error")) throw new Error("Workspace access was not granted.");
  controls.workspace.value = pending.workspace;
  controls.status.textContent = "Completing sign-in…";
  const response = await fetch("/token", {
    method: "POST",
    body: new URLSearchParams({
      grant_type: "authorization_code",
      code: params.get("code"),
      client_id: pending.clientID,
      redirect_uri: pending.redirectURI,
      code_verifier: pending.verifier,
      resource: pending.resource,
    }),
  });
  const {access_token: token} = await expectJSON(response, "Could not finish signing in.");
  if (!token) throw new Error("The server did not return an access token.");
  await connect(pending.workspace, token);
}

function newEventID() {
  const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ";
  const bytes = crypto.getRandomValues(new Uint8Array(10));
  let bits = BigInt(Date.now());
  for (const value of bytes) bits = (bits << 8n) | BigInt(value);
  let id = "";
  for (let i = 0; i < 26; i++) {
    id = alphabet[Number(bits & 31n)] + id;
    bits >>= 5n;
  }
  return id;
}

function workspaceValue() {
  const workspace = controls.workspace.value.trim();
  if (workspace) return workspace;
  controls.workspace.focus();
  controls.status.textContent = "Enter your workspace slug.";
  return "";
}

controls.connect.addEventListener("submit", async (event) => {
  event.preventDefault();
  const workspace = workspaceValue();
  if (!workspace) return;
  disconnect("Opening passkey sign-in…");
  const button = event.submitter || controls.connect.querySelector("button");
  button.disabled = true;
  try {
    await passkey(workspace);
  } catch (error) {
    controls.status.textContent = error.message || "Could not start sign-in.";
  } finally {
    button.disabled = false;
  }
});
controls.connectToken.addEventListener("submit", (event) => {
  event.preventDefault();
  const workspace = workspaceValue();
  const token = controls.token.value.trim();
  if (!workspace || !token) return;
  controls.token.value = "";
  void connect(workspace, token);
});
controls.disconnect.addEventListener("click", () => disconnect("Disconnected."));
controls.views.addEventListener("click", (event) => {
  const button = event.target.closest("button[data-view]");
  if (!button) return;
  view = button.dataset.view;
  for (const item of controls.views.querySelectorAll("button")) {
    item.setAttribute("aria-pressed", String(item === button));
  }
  render();
});
controls.ack.addEventListener("click", async () => {
  const current = session;
  if (!current?.brief) return;
  const sequence = current.brief.watermark;
  controls.ack.disabled = true;
  try {
    await call(current, "ack", {seq: sequence});
    if (session === current) {
      controls.actionStatus.textContent = "Acknowledged through event " + sequence + ".";
      await refresh(current);
    }
  } catch (error) {
    if (session === current) controls.actionStatus.textContent = error.message;
  } finally {
    controls.ack.disabled = false;
  }
});
controls.note.addEventListener("submit", async (event) => {
  event.preventDefault();
  const current = session;
  const body = controls.noteText.value.trim();
  if (!current || !body) return;
  if (current.note?.body !== body) current.note = {body, id: newEventID()};
  const button = event.submitter || controls.note.querySelector("button");
  button.disabled = true;
  try {
    await call(current, "note", {id: current.note.id, body_md: body});
    if (session === current) {
      current.note = undefined;
      if (controls.noteText.value.trim() === body) controls.noteText.value = "";
      controls.actionStatus.textContent = "Progress note posted.";
      scheduleRefresh(current);
    }
  } catch (error) {
    if (session === current) controls.actionStatus.textContent = error.message;
  } finally {
    button.disabled = false;
  }
});
finishPasskey().catch((error) => {
  controls.status.textContent = error.message || "Could not finish signing in.";
});
