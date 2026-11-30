package auth

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/blairjordan/worktrail/internal/ui"
)

// The dashboard is the signed-in home: pick a workspace, see the agents that
// can act in it, and add another one. It runs on the browser session, the same
// as /agents, so it only reads and revokes grants; workspace records stay
// behind agent credentials (see decisions 0001 and 0002).

type dashAgent struct {
	ID, Name, LastIP string
	Mine, Active     bool
	LastUsed         *time.Time
}

type connection struct {
	Client, Status string
	Scopes         []string
	Renews         bool
	Expires        time.Time
	AccessUntil    *time.Time
}

type workspacePage struct {
	CSRF, Workspace, Role, MCPURL string
	Workspaces                    []membership
	Agents, Inactive              []dashAgent
	ShowAll                       bool
	Selected                      *dashAgent
	Connections                   []connection
}

type workspacesPage struct {
	CSRF       string
	Owner      bool
	Workspaces []membership
	Failure    string
}

const dashNav = `{{define "nav"}}<a href="/workspaces">Workspaces</a><a href="/agents">API tokens</a><a href="/account">Account</a>{{end}}`

var workspacesTemplate = ui.Page("workspaces", dashNav+`
{{define "title"}}Workspaces{{end}}
{{define "layout"}}medium{{end}}
{{define "content"}}
<div class="page-header"><div><h1>Workspaces</h1><p>Each workspace has its own agents, tasks and handoffs.</p></div></div>
<div class="card">
{{if .Workspaces}}<ul class="list">{{range .Workspaces}}
<li><a class="list-item" href="/w/{{.Workspace}}"><span class="row"><span class="avatar" aria-hidden="true">{{initial .Workspace}}</span><span class="title">{{.Workspace}}</span></span><span class="badge badge-outline">{{.Role}}</span></a></li>
{{end}}</ul>
{{else}}<div class="empty"><h3>No workspaces yet</h3><p>Ask the server owner for an invitation.</p></div>{{end}}
</div>
{{if .Owner}}
<div class="card mt-6">
<div class="card-header"><h2>New workspace</h2><p>Use lowercase letters, digits and hyphens. You can't rename it later.</p></div>
<div class="card-content">
<form method="post" action="/workspaces" class="inline-form">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<div class="field"><label for="new-workspace">Workspace name</label><input id="new-workspace" name="workspace" maxlength="64" pattern="[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?" placeholder="team-project" required></div>
<button type="submit">Create workspace</button>
</form>
{{if .Failure}}<p role="alert">{{.Failure}}</p>{{end}}
</div></div>
{{end}}
{{end}}`)

var workspaceTemplate = ui.Page("workspace", dashNav+`
{{define "title"}}{{.Workspace}}{{end}}
{{define "content"}}
<div class="page-header">
<div>
<nav class="breadcrumb" aria-label="Breadcrumb"><a href="/workspaces">Workspaces</a><span aria-hidden="true">/</span><span>{{.Workspace}}</span></nav>
<h1>{{.Workspace}}</h1>
<p>{{len .Agents}} connected agent{{if ne (len .Agents) 1}}s{{end}} · you are {{.Role}}</p>
</div>
<div class="actions">
<a class="btn btn-outline" href="/board?workspace={{.Workspace}}">Open board</a>
<a class="btn" href="/w/{{.Workspace}}/connect">Add agent</a>
</div>
</div>
<div class="split">
<section class="card" aria-labelledby="agents-heading">
<div class="card-header pb-4"><h2 id="agents-heading">Agents</h2></div>
<div class="card-divider"></div>
{{if or .Agents .Inactive}}
<ul class="list">
{{range .Agents}}<li><a class="list-item" href="/w/{{$.Workspace}}?agent={{.ID}}{{if $.ShowAll}}&amp;all=1{{end}}"{{if and $.Selected (eq $.Selected.ID .ID)}} aria-current="true"{{end}}>
<span class="row"><span class="avatar" aria-hidden="true">{{initial .Name}}</span><span><span class="title">{{.Name}}</span><br><span class="meta">{{if .LastUsed}}Active {{ago .LastUsed}}{{else if not .Mine}}Another member's agent{{else}}Not used yet{{end}}</span></span></span>
<span class="badge badge-success">Connected</span></a></li>{{end}}
{{if .ShowAll}}{{range .Inactive}}<li><a class="list-item" href="/w/{{$.Workspace}}?agent={{.ID}}&amp;all=1"{{if and $.Selected (eq $.Selected.ID .ID)}} aria-current="true"{{end}}>
<span class="row"><span class="avatar" aria-hidden="true">{{initial .Name}}</span><span><span class="title muted">{{.Name}}</span><br><span class="meta">{{if .LastUsed}}Last active {{ago .LastUsed}}{{else}}Never used{{end}}</span></span></span>
<span class="badge badge-outline">Disconnected</span></a></li>{{end}}{{end}}
</ul>
{{if .Inactive}}<div class="card-divider"></div><div class="card-content py-3">{{if .ShowAll}}<a class="small muted" href="/w/{{.Workspace}}">Hide disconnected agents</a>{{else}}<a class="small muted" href="/w/{{.Workspace}}?all=1">Show {{len .Inactive}} disconnected agent{{if ne (len .Inactive) 1}}s{{end}}</a>{{end}}</div>{{end}}
{{if not .Agents}}{{if not .ShowAll}}<div class="empty"><h3>No connected agents</h3><p>Connect Claude Code, Codex, Cursor or a bot to share work here.</p><div class="actions"><a class="btn" href="/w/{{.Workspace}}/connect">Add agent</a></div></div>{{end}}{{end}}
{{else}}
<div class="empty"><h3>No agents yet</h3><p>Connect Claude Code, Codex, Cursor or a bot to share work here.</p><div class="actions"><a class="btn" href="/w/{{.Workspace}}/connect">Add agent</a></div></div>
{{end}}
</section>
<section class="card" aria-labelledby="details-heading">
{{with .Selected}}
<div class="card-header"><div class="row"><span class="avatar" aria-hidden="true">{{initial .Name}}</span><div><h2 id="details-heading">{{.Name}}</h2><p class="small muted mono">{{.ID}}</p></div></div></div>
<div class="card-content">
<dl class="kv">
<dt>Status</dt><dd>{{if .Active}}<span class="badge badge-success">Connected</span>{{else}}<span class="badge badge-outline">Disconnected</span>{{end}}</dd>
<dt>Owner</dt><dd>{{if .Mine}}You{{else}}Another member{{end}}</dd>
{{if .LastUsed}}<dt>Last active</dt><dd>{{ago .LastUsed}} <span class="muted small">({{utc .LastUsed}})</span></dd>{{end}}
{{if .LastIP}}<dt>Last address</dt><dd class="mono">{{.LastIP}}</dd>{{end}}
</dl>
</div>
<div class="card-divider"></div>
<div class="card-content">
<h3 class="mb-3">Connections</h3>
{{if $.Connections}}<div class="stack">{{range $.Connections}}
<div class="alert">
<div class="row between"><strong>{{.Client}}</strong>{{if eq .Status "Active"}}<span class="badge badge-success">Active</span>{{else}}<span class="badge badge-outline">{{.Status}}</span>{{end}}</div>
<dl class="kv small mt-2">
<dt>Permissions</dt><dd>{{range $i, $s := .Scopes}}{{if $i}} {{end}}<code>{{$s}}</code>{{end}}</dd>
<dt>Sign-in</dt><dd>{{if .Renews}}Renews automatically until {{utc .Expires}}{{else}}Ends {{utc .Expires}}{{end}}</dd>
{{if .AccessUntil}}<dt>Current token</dt><dd>Valid until {{utc .AccessUntil}}</dd>{{end}}
</dl>
</div>
{{end}}</div>{{else}}<p class="muted">No connections in this workspace.</p>{{end}}
</div>
{{if .Active}}{{if or .Mine (eq $.Role "owner")}}
<div class="card-divider"></div>
<div class="card-content">
<form method="post" action="/w/{{$.Workspace}}/agents/{{.ID}}/disconnect" data-confirm="Disconnect {{.Name}}? It will need to be approved again to reconnect.">
<input type="hidden" name="csrf" value="{{$.CSRF}}">
<div class="row between wrap">
<p class="small muted grow">{{if .Mine}}Signs this agent out everywhere. Its history stays.{{else}}Removes this agent from {{$.Workspace}}. Its history stays.{{end}}</p>
<button type="submit" class="btn-destructive-outline">{{if .Mine}}Disconnect agent{{else}}Remove from workspace{{end}}</button>
</div>
</form>
</div>
{{end}}{{end}}
{{else}}
<div class="empty"><h3 id="details-heading">Select an agent</h3><p>Choose an agent to see when it was last active and how it's connected.</p></div>
{{end}}
</section>
</div>
<section class="card mt-6" aria-labelledby="endpoint-heading">
<div class="card-header"><h2 id="endpoint-heading">Workspace MCP URL</h2><p>Any MCP client that supports OAuth can connect with this address.</p></div>
<div class="card-content"><div class="code"><pre id="mcp-url">{{.MCPURL}}</pre><button type="button" class="btn-outline btn-sm" data-copy="mcp-url">Copy</button></div></div>
</section>
{{end}}`)

func (s *Server) registerDashboard(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", s.home)
	mux.HandleFunc("GET /workspaces", s.workspacesPage)
	mux.HandleFunc("POST /workspaces", s.createWorkspacePage)
	mux.HandleFunc("GET /w/{workspace}", s.workspaceView)
	mux.HandleFunc("GET /w/{workspace}/connect", s.connectPage)
	mux.HandleFunc("POST /w/{workspace}/agents/{agent}/disconnect", s.disconnectAgent)
}

func dashboardPage(w http.ResponseWriter) {
	securePage(w)
	w.Header().Set("Content-Security-Policy", dashboardCSP)
}

// home opens the only workspace directly and lists them otherwise.
func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	dashboardPage(w)
	p, ok := s.human(w, r)
	if !ok {
		return
	}
	memberships, err := s.memberships(r.Context(), p.ID)
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	if len(memberships) == 1 {
		s.renderWorkspace(w, r, p.ID, p.CSRF, memberships, memberships[0])
		return
	}
	_ = workspacesTemplate.ExecuteTemplate(w, "page", workspacesPage{CSRF: p.CSRF, Owner: p.Owner, Workspaces: memberships})
}

func (s *Server) workspacesPage(w http.ResponseWriter, r *http.Request) {
	dashboardPage(w)
	p, ok := s.human(w, r)
	if !ok {
		return
	}
	memberships, err := s.memberships(r.Context(), p.ID)
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	_ = workspacesTemplate.ExecuteTemplate(w, "page", workspacesPage{CSRF: p.CSRF, Owner: p.Owner, Workspaces: memberships})
}

func (s *Server) createWorkspacePage(w http.ResponseWriter, r *http.Request) {
	dashboardPage(w)
	f, p, ok := s.humanForm(w, r)
	if !ok {
		return
	}
	failure := ""
	name := strings.TrimSpace(f.Get("workspace"))
	if !p.Owner {
		w.WriteHeader(http.StatusForbidden)
		failure = "Only the server owner can create workspaces."
	} else {
		created, err := s.createWorkspace(r.Context(), p.ID, name)
		switch {
		case errors.Is(err, ErrForbidden):
			w.WriteHeader(http.StatusBadRequest)
			failure = "Choose a name using lowercase letters, digits or hyphens."
		case err != nil:
			oauthError(w, "server_error")
			return
		case !created:
			w.WriteHeader(http.StatusConflict)
			failure = "That workspace name is already in use."
		default:
			http.Redirect(w, r, "/w/"+url.PathEscape(name), http.StatusSeeOther)
			return
		}
	}
	memberships, err := s.memberships(r.Context(), p.ID)
	if err != nil {
		return
	}
	_ = workspacesTemplate.ExecuteTemplate(w, "page", workspacesPage{CSRF: p.CSRF, Owner: p.Owner, Workspaces: memberships, Failure: failure})
}

// member returns the caller's membership in the workspace named in the path,
// writing a not-found page when there is none.
func (s *Server) member(w http.ResponseWriter, r *http.Request, user string) ([]membership, membership, bool) {
	memberships, err := s.memberships(r.Context(), user)
	if err != nil {
		oauthError(w, "server_error")
		return nil, membership{}, false
	}
	name := r.PathValue("workspace")
	for _, m := range memberships {
		if m.Workspace == name {
			return memberships, m, true
		}
	}
	http.Error(w, "Workspace not found.", http.StatusNotFound)
	return nil, membership{}, false
}

func (s *Server) workspaceView(w http.ResponseWriter, r *http.Request) {
	dashboardPage(w)
	p, ok := s.human(w, r)
	if !ok {
		return
	}
	memberships, m, ok := s.member(w, r, p.ID)
	if !ok {
		return
	}
	s.renderWorkspace(w, r, p.ID, p.CSRF, memberships, m)
}

func (s *Server) renderWorkspace(w http.ResponseWriter, r *http.Request, user, csrf string, memberships []membership, m membership) {
	ctx := r.Context()
	agents, err := s.workspaceAgents(ctx, user, m)
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	page := workspacePage{
		CSRF: csrf, Workspace: m.Workspace, Role: m.Role, Workspaces: memberships,
		MCPURL:  s.resource + "?workspace=" + url.QueryEscape(m.Workspace),
		ShowAll: r.URL.Query().Get("all") == "1",
	}
	selected := r.URL.Query().Get("agent")
	for i := range agents {
		if agents[i].Active {
			page.Agents = append(page.Agents, agents[i])
		} else {
			page.Inactive = append(page.Inactive, agents[i])
		}
		if agents[i].ID == selected {
			page.Selected = &agents[i]
		}
	}
	if page.Selected == nil && selected == "" && len(page.Agents) > 0 {
		page.Selected = &page.Agents[0]
	}
	if page.Selected != nil {
		if !page.Selected.Active {
			page.ShowAll = true
		}
		page.Connections, err = s.agentConnections(ctx, m.Workspace, page.Selected.ID)
		if err != nil {
			oauthError(w, "server_error")
			return
		}
	}
	_ = workspaceTemplate.ExecuteTemplate(w, "page", page)
}

// workspaceAgents lists agents with a grant in the workspace. Owners see every
// member's agents; other members see their own.
func (s *Server) workspaceAgents(ctx context.Context, user string, m membership) ([]dashAgent, error) {
	query := `SELECT a.id,a.name,a.user_id,a.last_used,a.last_ip,
		EXISTS (SELECT 1 FROM qw_oauth_families f JOIN qw_oauth_workspaces w ON w.family=f.id
		        WHERE f.agent_id=a.id AND w.workspace=? AND f.expires>? AND f.revoked=0)
		FROM qw_oauth_agents a
		WHERE EXISTS (SELECT 1 FROM qw_oauth_families f JOIN qw_oauth_workspaces w ON w.family=f.id
		              WHERE f.agent_id=a.id AND w.workspace=?)`
	args := []any{m.Workspace, s.now().Unix(), m.Workspace}
	if m.Role != "owner" {
		query += " AND a.user_id=?"
		args = append(args, user)
	}
	rows, err := s.db.QueryContext(ctx, s.sql(query+" ORDER BY a.last_used DESC,a.name,a.id LIMIT 200"), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var agents []dashAgent
	for rows.Next() {
		var a dashAgent
		var owner string
		var last int64
		if err := rows.Scan(&a.ID, &a.Name, &owner, &last, &a.LastIP, &a.Active); err != nil {
			return nil, err
		}
		a.Mine = owner == user
		if a.Mine && last > 0 {
			t := time.Unix(last, 0).UTC()
			a.LastUsed = &t
		} else {
			a.LastIP = ""
		}
		if a.Name == "" {
			a.Name = "?"
		}
		agents = append(agents, a)
	}
	return agents, rows.Err()
}

func (s *Server) agentConnections(ctx context.Context, workspace, agent string) ([]connection, error) {
	rows, err := s.db.QueryContext(ctx, s.sql(`SELECT f.client_id,COALESCE(c.name,''),f.scopes,f.expires,f.revoked,f.refresh_allowed,
		COALESCE((SELECT MAX(t.expires) FROM qw_oauth_tokens t WHERE t.family=f.id AND t.kind='access'),0)
		FROM qw_oauth_families f JOIN qw_oauth_workspaces w ON w.family=f.id AND w.workspace=?
		LEFT JOIN qw_oauth_clients c ON c.id=f.client_id
		WHERE f.agent_id=? ORDER BY f.revoked,f.expires DESC LIMIT 50`), workspace, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := s.now().Unix()
	var result []connection
	for rows.Next() {
		var client, name, scopes string
		var expires, revoked, refresh, access int64
		if err := rows.Scan(&client, &name, &scopes, &expires, &revoked, &refresh, &access); err != nil {
			return nil, err
		}
		c := connection{Client: clientLabel(client, name), Scopes: strings.Fields(scopes), Renews: refresh != 0, Expires: time.Unix(expires, 0).UTC()}
		switch {
		case revoked != 0:
			c.Status = "Disconnected"
		case expires <= now:
			c.Status = "Expired"
		default:
			c.Status = "Active"
			if access > now {
				t := time.Unix(min(access, expires), 0).UTC()
				c.AccessUntil = &t
			}
		}
		result = append(result, c)
	}
	return result, rows.Err()
}

func clientLabel(id, name string) string {
	switch {
	case id == apiTokenClient:
		return "API token"
	case id == cliClient:
		return "Worktrail CLI"
	case name != "":
		return name
	}
	return "Unnamed client"
}

func (s *Server) disconnectAgent(w http.ResponseWriter, r *http.Request) {
	securePage(w)
	_, p, ok := s.humanForm(w, r)
	if !ok {
		return
	}
	_, m, ok := s.member(w, r, p.ID)
	if !ok {
		return
	}
	agent := r.PathValue("agent")
	if !validOpaque(agent, "ag_") {
		http.Error(w, "Agent not found.", http.StatusNotFound)
		return
	}
	ctx := r.Context()
	var owner string
	err := s.db.QueryRowContext(ctx, s.sql(`SELECT user_id FROM qw_oauth_agents WHERE id=?`), agent).Scan(&owner)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		http.Error(w, "Agent not found.", http.StatusNotFound)
		return
	case err != nil:
		oauthError(w, "server_error")
		return
	case owner == p.ID:
		err = s.revokeOwnedAgent(ctx, p.ID, agent)
	case m.Role == "owner":
		_, err = s.db.ExecContext(ctx, s.sql(`DELETE FROM qw_oauth_workspaces WHERE workspace=?
			AND family IN (SELECT id FROM qw_oauth_families WHERE agent_id=?)`), m.Workspace, agent)
	default:
		http.Error(w, "Only the workspace owner can remove another member's agent.", http.StatusForbidden)
		return
	}
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	http.Redirect(w, r, "/w/"+url.PathEscape(m.Workspace)+"?agent="+url.QueryEscape(agent)+"&all=1", http.StatusSeeOther)
}

const dashboardCSP = browserCSP
