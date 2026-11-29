package auth

import (
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	apiTokenClient = "worktrail-api-token"
	apiTokenScopes = "state:read state:write handoff:send handoff:receive"
	apiTokenTTL    = 7 * 24 * time.Hour
)

var apiTokenTemplate = template.Must(template.New("api-token").Parse(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>API token created · Worktrail</title>
<main><h1>API token created</h1>
<p>Copy this token now. Worktrail displays it only here.</p>
<p><code id="api-token">{{.Token}}</code></p>
<p>Use it as a bearer token or set it as the <code>WORKTRAIL_TOKEN</code> secret for your CI job.</p>
<dl><dt>Agent</dt><dd>{{.Name}}</dd>
<dt>Workspace</dt><dd>{{.Workspace}}</dd>
<dt>Permissions</dt><dd>{{.Scopes}}</dd>
<dt>Expires</dt><dd>{{.Expires.Format "2006-01-02 15:04 UTC"}}</dd></dl>
<p><a href="/agents">Manage agents</a></p></main></html>`))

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
	_ = apiTokenTemplate.Execute(w, struct {
		Token, Name, Workspace, Scopes string
		Expires                        time.Time
	}{token, a.Name, a.Workspaces[0], a.Scopes, expires})
}
