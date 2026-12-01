package auth

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/blairjordan/worktrail/internal/ui"
)

type accessGrant struct {
	Agent, User, Scopes string
	Role                string
}

func roleAllows(role, scope string) bool {
	switch role {
	case "owner":
		return scope == "" || hasScope(strings.Join(supportedScopes, " "), scope)
	case "member":
		return scope == "" || (scope != "admin" && hasScope(strings.Join(supportedScopes, " "), scope))
	case "viewer":
		return scope == "" || scope == "state:read"
	}
	return false
}

func (s *Server) Authenticate(r *http.Request, workspace, scope string) (string, error) {
	g, err := s.access(r, workspace, scope)
	return g.Agent, err
}

func (s *Server) access(r *http.Request, workspace, scope string) (accessGrant, error) {
	var g accessGrant
	headers := r.Header.Values("Authorization")
	if len(headers) != 1 {
		return g, ErrUnauthorized
	}
	auth := strings.Fields(headers[0])
	if len(auth) != 2 || !strings.EqualFold(auth[0], "bearer") || !validOpaque(auth[1], "cmn_a_") {
		return g, ErrUnauthorized
	}
	ctx := r.Context()
	now := s.now().Unix()
	rows, err := s.db.QueryContext(ctx, s.sql(`SELECT a.id,a.user_id,f.scopes,w.workspace,m.role,a.last_used
		FROM qw_oauth_tokens t JOIN qw_oauth_families f ON f.id=t.family
		JOIN qw_oauth_agents a ON a.id=f.agent_id
		JOIN qw_oauth_workspaces w ON w.family=f.id
		JOIN qw_oauth_members m ON m.workspace=w.workspace AND m.user_id=a.user_id
		WHERE t.hash=? AND t.kind='access' AND t.expires>? AND f.expires>? AND f.revoked=0 AND f.resource=?`),
		digest(auth[1]), now, now, s.resource)
	if err != nil {
		return g, err
	}
	var lastUsed int64
	var live, allowed, upgradeable bool
	var matched accessGrant
	for rows.Next() {
		var rowWorkspace string
		if err := rows.Scan(&g.Agent, &g.User, &g.Scopes, &rowWorkspace, &g.Role, &lastUsed); err != nil {
			rows.Close()
			return accessGrant{}, err
		}
		var anyScope bool
		for _, capability := range strings.Fields(g.Scopes) {
			anyScope = anyScope || roleAllows(g.Role, capability)
		}
		live = live || anyScope
		if !anyScope || (workspace != "" && rowWorkspace != workspace) || !roleAllows(g.Role, scope) {
			continue
		}
		if scope != "" && !hasScope(g.Scopes, scope) {
			upgradeable = true
			continue
		}
		allowed = true
		matched = g
	}
	rowErr := rows.Err()
	closeErr := rows.Close()
	if rowErr != nil || closeErr != nil {
		return accessGrant{}, errors.Join(rowErr, closeErr)
	}
	if !live {
		return accessGrant{}, ErrUnauthorized
	}
	if !allowed {
		if upgradeable {
			return accessGrant{}, ErrInsufficientScope
		}
		return accessGrant{}, ErrForbidden
	}
	if lastUsed <= now-60 {
		_, _ = s.db.ExecContext(ctx, s.sql(`UPDATE qw_oauth_agents SET last_used=?,last_ip=?
			WHERE id=? AND last_used<=?`), now, remoteIP(r.RemoteAddr), matched.Agent, now-60)
	}
	return matched, nil
}

type Agent struct {
	ID       string     `json:"id"`
	Name     string     `json:"name"`
	Active   bool       `json:"active"`
	LastUsed *time.Time `json:"last_used,omitempty"`
	LastIP   string     `json:"last_ip,omitempty"`
}

func (s *Server) ListAgents(r *http.Request, workspace string) ([]Agent, error) {
	if workspace == "" {
		return nil, ErrForbidden
	}
	g, err := s.access(r, workspace, "")
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	query := `SELECT a.id,a.name,a.user_id,a.last_used,a.last_ip,
		EXISTS (SELECT 1 FROM qw_oauth_families f JOIN qw_oauth_workspaces w ON w.family=f.id
		        WHERE f.agent_id=a.id AND w.workspace=? AND f.expires>? AND f.revoked=0)
		FROM qw_oauth_agents a
		WHERE EXISTS (SELECT 1 FROM qw_oauth_families f JOIN qw_oauth_workspaces w ON w.family=f.id
		              WHERE f.agent_id=a.id AND w.workspace=?)`
	args := []any{workspace, s.now().Unix(), workspace}
	admin := g.Role == "owner" && hasScope(g.Scopes, "admin")
	// Whoever may read the workspace already sees every agent ID on its
	// events, so it may also learn which name each ID stands for.
	reader := roleAllows(g.Role, "state:read") && hasScope(g.Scopes, "state:read")
	if !admin && !reader {
		query += " AND a.id=?"
		args = append(args, g.Agent)
	}
	agents, err := s.scanAgents(ctx, query+" ORDER BY a.name,a.id LIMIT 200", args, g.User)
	if err != nil || admin {
		return agents, err
	}
	// When and from where another agent last connected stays with its
	// administrators.
	for i := range agents {
		if agents[i].ID != g.Agent {
			agents[i].LastUsed, agents[i].LastIP = nil, ""
		}
	}
	return agents, nil
}

func (s *Server) scanAgents(ctx context.Context, query string, args []any, user string) ([]Agent, error) {
	rows, err := s.db.QueryContext(ctx, s.sql(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]Agent, 0)
	for rows.Next() {
		var agent Agent
		var owner string
		var last int64
		if err := rows.Scan(&agent.ID, &agent.Name, &owner, &last, &agent.LastIP, &agent.Active); err != nil {
			return nil, err
		}
		if user == owner && last > 0 {
			t := time.Unix(last, 0).UTC()
			agent.LastUsed = &t
		} else {
			agent.LastIP = ""
		}
		result = append(result, agent)
	}
	return result, rows.Err()
}

func (s *Server) RevokeAgent(r *http.Request, workspace, target string) error {
	if workspace == "" || !validOpaque(target, "ag_") {
		return ErrForbidden
	}
	g, err := s.access(r, workspace, "")
	if err != nil {
		return err
	}
	ctx := r.Context()
	if target == g.Agent {
		return s.revokeOwnedAgent(ctx, g.User, target)
	}
	if g.Role != "owner" || !hasScope(g.Scopes, "admin") {
		return ErrForbidden
	}
	_, err = s.db.ExecContext(ctx, s.sql(`DELETE FROM qw_oauth_workspaces WHERE workspace=?
		AND family IN (SELECT id FROM qw_oauth_families WHERE agent_id=?)`), workspace, target)
	return err
}

func (s *Server) revokeOwnedAgent(ctx context.Context, user, agent string) error {
	_, err := s.db.ExecContext(ctx, s.sql(`UPDATE qw_oauth_families SET revoked=?
		WHERE agent_id=(SELECT id FROM qw_oauth_agents WHERE id=? AND user_id=?) AND revoked=0`),
		s.now().Unix(), agent, user)
	return err
}

var workspacePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}[a-z0-9]$`)

func validWorkspace(workspace string) bool {
	return workspacePattern.MatchString(workspace) ||
		(len(workspace) == 1 && strings.ContainsRune("abcdefghijklmnopqrstuvwxyz0123456789", rune(workspace[0])))
}

func (s *Server) CanInvite(ctx context.Context, owner, workspace string) error {
	if workspace == "personal" || !validWorkspace(workspace) || owner == "" {
		return ErrForbidden
	}
	var allowed int
	err := s.db.QueryRowContext(ctx, s.sql(`SELECT 1 FROM qw_oauth_members WHERE workspace=? AND user_id=? AND role='owner'`),
		workspace, owner).Scan(&allowed)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrForbidden
	}
	return err
}

func (s *Server) createWorkspace(ctx context.Context, user, workspace string) (bool, error) {
	if !validWorkspace(workspace) || workspace == "personal" {
		return false, ErrForbidden
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	created, err := tx.ExecContext(ctx, s.sql(`INSERT INTO qw_oauth_workspace_names (name)
		VALUES (?) ON CONFLICT DO NOTHING`), workspace)
	if err != nil {
		return false, err
	}
	n, err := created.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, s.sql(`INSERT INTO qw_oauth_members (workspace,user_id,role) VALUES (?,?,'owner')`),
		workspace, user); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

var agentsTemplate = ui.Page("agents", dashNav+`
{{define "title"}}Agents and API tokens{{end}}
{{define "layout"}}medium{{end}}
{{define "content"}}
<div class="page-header"><div><h1>Agents and API tokens</h1><p>Every agent you've approved, across all your workspaces. To add one, open a <a href="/workspaces">workspace</a>.</p></div></div>
<section class="card" aria-labelledby="all-agents">
<div class="card-header pb-4"><h2 id="all-agents">Your agents</h2></div>
<div class="card-divider"></div>
<ul class="list">{{range .Agents}}<li class="list-item">
<span class="row"><span class="avatar" aria-hidden="true">{{initial .Name}}</span><span><span class="title">{{.Name}}</span><br><span class="meta">{{if .LastUsed}}Active {{ago .LastUsed}}{{if .LastIP}} from {{.LastIP}}{{end}}{{else}}Not used yet{{end}}</span></span></span>
<span class="actions">{{if .Active}}<span class="badge badge-success">Connected</span><form method="post" action="/agents">
<input type="hidden" name="csrf" value="{{$.CSRF}}">
<input type="hidden" name="agent_id" value="{{.ID}}"><button name="action" value="revoke" class="btn-destructive-outline btn-sm">Revoke</button>
</form>{{else}}<span class="badge badge-outline">Disconnected</span>{{end}}</span></li>{{else}}<li class="empty">No agents have been authorized.</li>{{end}}</ul>
</section>
{{if .Memberships}}
<section class="card mt-6" id="api-token-form" aria-labelledby="token-heading">
<div class="card-header"><h2 id="token-heading">Create an API token</h2><p>For CI jobs and scripts. API tokens expire after seven days. Choose one workspace and only the permissions the job needs.</p></div>
<div class="card-content">
<form method="post" action="/agents">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<div class="field"><label for="api-token-agent">Agent name</label><input id="api-token-agent" name="agent_name" maxlength="100" placeholder="nightly-ci" required></div>
<div class="field"><label for="api-token-workspace">Workspace</label>
<select id="api-token-workspace" name="workspace" required>
{{range .Memberships}}<option value="{{.Workspace}}">{{.Workspace}} ({{.Role}})</option>{{end}}
</select></div>
<fieldset><legend>Permissions</legend>
{{range .TokenScopes}}<label class="check"><input type="checkbox" name="scope" value="{{.Name}}" {{if .Selected}}checked{{end}}> {{.Name}}</label>{{end}}
</fieldset>
<button name="action" value="create_token" class="mt-6">Create token</button>
</form>
</div></section>{{end}}
{{end}}`)

func (s *Server) agentPage(w http.ResponseWriter, r *http.Request) {
	securePage(w)
	if r.Method == http.MethodPost {
		f, p, ok := s.humanForm(w, r, "scope")
		if !ok {
			return
		}
		switch f.Get("action") {
		case "create_token":
			s.createAPIToken(w, r, p.ID, f)
			return
		case "revoke":
			if !validOpaque(f.Get("agent_id"), "ag_") {
				oauthError(w, "invalid_request")
				return
			}
			if err := s.revokeOwnedAgent(r.Context(), p.ID, f.Get("agent_id")); err != nil {
				oauthError(w, "server_error")
				return
			}
		case "workspace":
			if !p.Owner {
				http.Error(w, "Workspace creation requires the server owner.", http.StatusForbidden)
				return
			}
			created, err := s.createWorkspace(r.Context(), p.ID, f.Get("workspace"))
			switch {
			case errors.Is(err, ErrForbidden):
				http.Error(w, "Choose a workspace name using lowercase letters, digits, or hyphens.", http.StatusBadRequest)
				return
			case err != nil:
				oauthError(w, "server_error")
				return
			case !created:
				http.Error(w, "This workspace name is already in use.", http.StatusConflict)
				return
			}
		default:
			oauthError(w, "invalid_request")
			return
		}
		http.Redirect(w, r, "/agents", http.StatusSeeOther)
		return
	}
	p, ok := s.human(w, r)
	if !ok {
		return
	}
	agents, err := s.scanAgents(r.Context(), `SELECT a.id,a.name,a.user_id,a.last_used,a.last_ip,
		EXISTS (SELECT 1 FROM qw_oauth_families f JOIN qw_oauth_workspaces w ON w.family=f.id
		        JOIN qw_oauth_members m ON m.workspace=w.workspace AND m.user_id=a.user_id
		        WHERE f.agent_id=a.id AND f.expires>? AND f.revoked=0)
		FROM qw_oauth_agents a WHERE a.user_id=? ORDER BY a.name,a.id LIMIT 200`,
		[]any{s.now().Unix(), p.ID}, p.ID)
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	memberships, err := s.memberships(r.Context(), p.ID)
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	_ = agentsTemplate.ExecuteTemplate(w, "page", struct {
		CSRF        string
		Owner       bool
		Agents      []Agent
		Memberships []membership
		TokenScopes []choice
	}{p.CSRF, p.Owner, agents, memberships, apiTokenChoices(memberships)})
}
