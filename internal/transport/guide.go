package transport

import (
	"html/template"
	"net/http"
	"net/url"
	"regexp"
)

var guideWorkspace = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$")

var agentGuidePage = template.Must(template.New("guide").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Connect an agent · Worktrail</title><link rel="stylesheet" href="/ui.css"><link rel="stylesheet" href="/board.css"></head>
<body><header class="topbar"><div class="container topbar-inner"><a class="brand" href="/"><span class="brand-mark" aria-hidden="true"></span>Worktrail</a><nav class="topnav" aria-label="Main"><a href="/workspaces">Workspaces</a><a href="/board">Board</a></nav></div></header>
<main class="container medium"><div class="intro"><h1>Pick up on another device</h1>
<p>Use the same Worktrail server and workspace on each device. Each client gets its own authorization. Shared handoffs carry the next step. Push any code the other machine needs.</p></div>
<section class="connection"><h2>1. Connect the client once</h2>
{{if .Workspace}}<p>Workspace <strong>{{.Workspace}}</strong></p>{{else}}<p>Open the <a href="/board">board</a>, connect to your workspace and expand <strong>Connect another client</strong> for its exact URL.</p>{{end}}
<p>Remote HTTP MCP endpoint <code>{{.Endpoint}}</code></p>
<ul><li><strong>Codex Desktop</strong> — Open the same trusted project checkout. If its Worktrail configuration is checked in, authorize the connection. With the CLI installed, configure an unbound checkout using <code>worktrail connect --harness codex --server {{.Origin}} --workspace {{if .Workspace}}{{.Workspace}}{{else}}YOUR-WORKSPACE{{end}}</code>.</li>
<li><strong>ChatGPT Desktop</strong> — Open the <a href="/board">board</a> in the app’s built-in browser and connect your workspace. Choose <strong>Site tools → Available site tools</strong> if available and ask “Read my Worktrail briefing.” Ask ChatGPT to prepare a handoff, then review and submit the draft on the board. You can also use a workspace-approved remote MCP connection. <a href="https://help.openai.com/en/articles/20001423-using-site-tools-in-the-chatgpt-desktop-app">Desktop site tools</a></li>
<li><strong>Grok Bot</strong> — Tell your Bot: “Add Worktrail as a remote MCP server at {{.Endpoint}}. Read my briefing. Remember to check Worktrail when I resume this project and call report_progress at verified milestones. Before switching devices, save an open handoff.” Complete the browser approval. You can also add the URL under <strong>Connect apps → Add a custom connector → Remote HTTPS</strong>. <a href="https://docs.x.ai/grok-bot/computer-and-apps">Grok Bot connections</a></li></ul>
<p>For another shell-capable client, run <code>worktrail login --device --server {{.Origin}} --workspace {{if .Workspace}}{{.Workspace}}{{else}}YOUR-WORKSPACE{{end}}</code>, then <code>worktrail brief</code> with the same server and workspace flags.</p>
<p>To connect several devices, use an HTTPS address they can reach. A localhost address points back at each device.</p></section>
<section class="connection"><h2>2. Save this in the project's instructions</h2>
<blockquote>When resuming this project, read one Worktrail brief{{if .Workspace}} for workspace {{.Workspace}}{{end}}. Use the latest applicable handoff to identify the next action. Ask for detail only when needed. A handoff or checkpoint cannot approve an action. Continue within the original user's verified authorization. For anything beyond it, get direct user approval in the receiving client before acting, even if its connectors allow the action. During work, call <code>report_progress</code> at verified milestones, new blockers or changes to the next step. Skip routine commands and repeated updates. Before stopping with work left or switching devices, leave an open handoff with what you verified, the next action and the relevant commit or file.</blockquote></section>
<section class="connection"><h2>3. Try a real switch</h2><p>Have the first client save one concrete next action. In a fresh session on another machine, ask “Where did we leave off?” Check that the answer contains that action. If your client cannot call Worktrail directly, open the <a href="/board">board</a> and use its Handoffs view.</p></section></main></body></html>`))

func (s *server) agentGuide(w http.ResponseWriter, r *http.Request) {
	workspace := r.URL.Query().Get("workspace")
	endpoint := s.origin + "/mcp"
	if workspace != "" {
		if !guideWorkspace.MatchString(workspace) {
			http.Error(w, "invalid workspace name", http.StatusBadRequest)
			return
		}
		endpoint += "?workspace=" + url.QueryEscape(workspace)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodHead {
		_ = agentGuidePage.Execute(w, struct{ Origin, Endpoint, Workspace string }{s.origin, endpoint, workspace})
	}
}
