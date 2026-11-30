package auth

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/blairjordan/worktrail/internal/ui"
)

const (
	apiTokenClient = "worktrail-api-token"
	apiTokenScopes = "state:read state:write handoff:send handoff:receive"
	apiTokenTTL    = 7 * 24 * time.Hour
)

var apiTokenTemplate = ui.Page("api-token", `
{{define "title"}}API token created{{end}}
{{define "layout"}}medium{{end}}
{{define "content"}}
<div class="card">
<div class="card-header"><h1>API token created</h1><p>Copy this token now. Worktrail shows it only once.</p></div>
<div class="card-content stack">
<div class="code"><pre><code id="api-token">{{.Token}}</code></pre><button type="button" class="btn-outline btn-sm" data-copy="api-token">Copy</button></div>
<p class="muted">Use it as a bearer token, or store it as the <code>WORKTRAIL_TOKEN</code> secret for your CI job.</p>
<dl class="kv"><dt>Agent</dt><dd>{{.Name}}</dd>
<dt>Workspace</dt><dd>{{.Workspace}}</dd>
<dt>Permissions</dt><dd>{{.Scopes}}</dd>
<dt>Expires</dt><dd>{{.Expires.Format "2006-01-02 15:04 UTC"}}</dd></dl>
</div>
<div class="card-footer"><a class="btn btn-outline" href="/agents">Manage agents</a><a class="btn btn-ghost" href="/w/{{.Workspace}}">Back to {{.Workspace}}</a></div>
</div>
{{end}}`)

func apiTokenChoices(memberships []membership) []choice {
	var choices []choice
	for _, scope := range strings.Fields(apiTokenScopes) {
		for _, m := range memberships {
			if roleAllows(m.Role, scope) {
				choices = append(choices, choice{Name: scope, Selected: scope == "state:read"})
				break
			}
		}
	}
	return choices
}

func (s *Server) createAPIToken(w http.ResponseWriter, r *http.Request, user string, f url.Values) {
	a, ok := submittedApproval(f, apiTokenScopes)
	if !ok || len(a.Workspaces) != 1 {
		http.Error(w, "Choose one workspace, permitted scopes, and an agent name.", http.StatusBadRequest)
		return
	}
	if !s.allow("api-token:"+user, 10, time.Minute) {
		oauthError(w, "temporarily_unavailable")
		return
	}
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	defer tx.Rollback()
	expires := s.now().Add(apiTokenTTL).UTC()
	family, err := s.createFamily(ctx, tx, user, apiTokenClient, s.resource, 0, expires.Unix(), a)
	if errors.Is(err, ErrForbidden) {
		http.Error(w, "You need workspace membership and permission for every selected scope.", http.StatusForbidden)
		return
	}
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	token, err := s.issue(ctx, tx, family, "access", "cmn_a_", expires.Unix())
	if err != nil || tx.Commit() != nil {
		oauthError(w, "server_error")
		return
	}
	_ = apiTokenTemplate.ExecuteTemplate(w, "page", struct {
		Token, Name, Workspace, Scopes string
		Expires                        time.Time
	}{token, a.Name, a.Workspaces[0], a.Scopes, expires})
}
