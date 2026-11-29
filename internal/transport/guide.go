package transport

import (
	"html/template"
	"net/http"
	"net/url"
	"regexp"
)

var guideWorkspace = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$")

var agentGuidePage = template.Must(template.New("guide").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Connect an agent · Worktrail</title><link rel="stylesheet" href="/board.css"></head>
<body><header class="masthead"><div class="shell topbar"><a class="wordmark" href="/board">Worktrail</a></div></header>
<main class="shell"><div class="intro"><h1>Pick up on another device</h1>
<p>Use the same Worktrail server and workspace on each device. Each client gets its own authorization. Shared handoffs carry the next step. Push any code the other machine needs.</p></div>
<section class="connection"><h2>1. Connect the client once</h2>
{{if .Workspace}}<p>Workspace <strong>{{.Workspace}}</strong></p>{{else}}<p>Open the <a href="/board">board</a>, connect to your workspace and expand <strong>Connect another client</strong> for its exact URL.</p>{{end}}
<p>Remote HTTP MCP endpoint <code>{{.Endpoint}}</code></p>
<ul><li><strong>Codex Desktop</strong> — Open the same trusted project checkout. If its Worktrail configuration is checked in, authorize the connection. With the CLI installed, configure an unbound checkout using <code>worktrail connect --harness codex --server {{.Origin}} --workspace {{if .Workspace}}{{.Workspace}}{{else}}YOUR-WORKSPACE{{end}}</code>.</li>
<li><strong>ChatGPT Desktop</strong> — If your workspace offers custom MCP apps, configure the endpoint on ChatGPT web and enable the app wherever it is available. Put the instruction below in the project you return to. Verify a real read in the desktop session.</li>
<li><strong>Grokbot</strong> — If your client offers remote HTTP MCP with OAuth, add the endpoint. If it can run commands, use <code>worktrail login --device</code> and <code>worktrail brief</code> with the server and workspace flags above. Give each device its own agent name. Otherwise use the board.</li></ul>
<p>To connect several devices, use an HTTPS address they can reach. A localhost address points back at each device.</p></section>
<section class="connection"><h2>2. Save this in the project's instructions</h2>
<blockquote>When resuming this project, read one Worktrail brief{{if .Workspace}} for workspace {{.Workspace}}{{end}}. Use the latest applicable handoff to identify the next action. Ask for detail only when needed. At a milestone, blocker or stopping point, record what you verified, the next action and the relevant commit or file. Leave the handoff open for whichever device I use next.</blockquote></section>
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
