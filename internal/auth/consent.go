package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/blairjordan/worktrail/internal/identity"
	"github.com/blairjordan/worktrail/internal/ui"
)

type authorization struct {
	User, Client, Redirect, Resource, Scopes, Challenge, State string
	RefreshAllowed                                             int
}

type consentData struct {
	Action, Request, CSRF, Client, Source, DeviceCode, Agent string
	Workspaces                                               []choice
	Scopes                                                   []choice
}

type choice struct {
	Name     string
	Selected bool
}

var consentTemplate = ui.Page("consent", `
{{define "title"}}Connect {{.Client}}{{end}}
{{define "layout"}}narrow{{end}}
{{define "content"}}
<div class="card">
<div class="card-header"><h1>Connect {{.Client}}</h1>
<p>{{if .Source}}{{.Source}}. {{end}}This client is asking to work in your Worktrail workspace as an agent.</p></div>
<div class="card-content">
{{if .DeviceCode}}<div class="alert mb-3">Check that your device shows <strong class="mono">{{.DeviceCode}}</strong> before you approve.</div>{{end}}
<form method="post" action="{{.Action}}">
<input type="hidden" name="request" value="{{.Request}}">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<div class="field"><label for="agent-name">Agent name</label>
<input id="agent-name" name="agent_name" maxlength="100" value="{{.Agent}}" placeholder="laptop-claude-code" aria-describedby="agent-hint" required>
<span class="hint" id="agent-hint">Name it after the machine and client so you can tell agents apart. Reusing a name continues that agent and replaces its earlier sign-in.</span></div>
<fieldset><legend>Workspaces</legend>
{{range .Workspaces}}<label class="check"><input type="checkbox" name="workspace" value="{{.Name}}" {{if .Selected}}checked{{end}}> {{.Name}}</label>{{else}}<p class="muted">No workspace memberships are available.</p>{{end}}
</fieldset>
<fieldset><legend>Permissions</legend>
{{range .Scopes}}<label class="check"><input type="checkbox" name="scope" value="{{.Name}}" {{if .Selected}}checked{{end}}> {{.Name}}</label>{{end}}
</fieldset>
<div class="actions mt-6">{{if .Workspaces}}<button name="action" value="approve" class="btn-lg grow">Approve</button>{{end}}
<button name="action" value="deny" class="btn-outline btn-lg" formnovalidate>Deny</button></div>
</form>
</div></div>
{{end}}`)

// returnTemplate hands the browser back to the client after a consent decision.
// A 303 from the form POST would make browsers apply form-action to every hop of
// the client's own redirect chain (for example www.cursor.com -> cursor.com) and
// silently drop the navigation. A meta refresh and a link are ordinary
// navigations, so they are not limited by form-action, and the person sees the
// outcome instead of an unchanged form they may submit again.
var returnTemplate = ui.Page("return", `
{{define "head"}}{{if .URL}}<meta http-equiv="refresh" content="0;url={{.URL}}">{{end}}{{end}}
{{define "title"}}{{.Title}}{{end}}
{{define "layout"}}narrow{{end}}
{{define "content"}}
<div class="card">
<div class="card-header"><h1>{{.Title}}</h1><p>{{.Message}}</p></div>
{{if .URL}}<div class="card-content">
<p><a id="return" href="{{.URL}}" class="btn btn-block">Continue to {{.Host}}</a></p>
<p class="small muted mt-2">You can close this tab once {{.Host}} has opened.</p>
</div>{{else}}<div class="card-content"><a class="btn btn-outline" href="/">Go to your workspace</a></div>{{end}}
</div>
{{end}}`)

type returnPage struct {
	Title, Message, URL, Host string
}

func renderReturn(w http.ResponseWriter, status int, page returnPage) {
	w.WriteHeader(status)
	_ = returnTemplate.ExecuteTemplate(w, "page", page)
}

// Pages load only the shared stylesheet and script from this origin.
const browserCSP = "default-src 'none'; style-src 'self'; script-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"

func securePage(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", browserCSP)
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func (s *Server) human(w http.ResponseWriter, r *http.Request) (identity.Principal, bool) {
	if s.humans != nil {
		if p, ok := s.humans.Authenticate(r); ok && p.ID != "" {
			return p, true
		}
	}
	if r.Method == http.MethodGet {
		http.Redirect(w, r, "/login?return_to="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
	} else {
		http.Error(w, "Sign in again before approving this request.", http.StatusUnauthorized)
	}
	return identity.Principal{}, false
}

func (s *Server) humanForm(w http.ResponseWriter, r *http.Request, multi ...string) (url.Values, identity.Principal, bool) {
	p, ok := s.human(w, r)
	if !ok {
		return nil, p, false
	}
	f, ok := form(w, r, multi...)
	if !ok {
		return nil, p, false
	}
	if !s.humans.CheckCSRF(r) {
		http.Error(w, "Invalid browser form.", http.StatusForbidden)
		return nil, p, false
	}
	return f, p, true
}

func validChallenge(value string) bool {
	if len(value) != 43 {
		return false
	}
	v, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return err == nil && len(v) == sha256.Size
}

func challengeFor(verifier string) string {
	if len(verifier) < 43 || len(verifier) > 128 {
		return ""
	}
	for _, c := range verifier {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.ContainsRune("-._~", c)) {
			return ""
		}
	}
	hash := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(hash[:])
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	securePage(w)
	if len(r.URL.RawQuery) > 8<<10 {
		oauthError(w, "invalid_request")
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		oauthError(w, "invalid_request")
		return
	}
	for _, values := range q {
		if len(values) != 1 {
			oauthError(w, "invalid_request")
			return
		}
	}
	p, ok := s.human(w, r)
	if !ok {
		return
	}
	a := authorization{
		User: p.ID, Client: q.Get("client_id"), Redirect: q.Get("redirect_uri"),
		Resource: s.resource, Challenge: q.Get("code_challenge"), State: q.Get("state"),
	}
	client, err := s.client(r.Context(), a.Client, remoteIP(r.RemoteAddr), true)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !client.matchesRedirect(a.Redirect)) {
		oauthError(w, "invalid_request")
		return
	}
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	var code string
	a.Scopes, ok = scopes(q.Get("scope"))
	switch {
	case len(a.State) > 1024:
		oauthError(w, "invalid_request")
		return
	case q.Get("response_type") != "code":
		code = "unsupported_response_type"
	case !client.grants("authorization_code"):
		code = "unauthorized_client"
	case !s.matchesResource(q.Get("resource")):
		code = "invalid_target"
	case q.Get("code_challenge_method") != "S256" || !validChallenge(a.Challenge):
		code = "invalid_request"
	case !ok:
		code = "invalid_scope"
	}
	if code != "" {
		s.callback(w, r, a.Redirect, a.State, "", code)
		return
	}
	if !s.allow("consent:"+p.ID, 40, time.Minute) {
		oauthError(w, "temporarily_unavailable")
		return
	}
	id, err := randomValue("req_")
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	if client.grants("refresh_token") {
		a.RefreshAllowed = 1
	}
	if _, err := s.db.ExecContext(r.Context(), s.sql(`INSERT INTO qw_oauth_authorizations
		(id,user_id,client_id,redirect,resource,scopes,challenge,state,expires,refresh_allowed) VALUES (?,?,?,?,?,?,?,?,?,?)`),
		digest(id), a.User, a.Client, a.Redirect, a.Resource, a.Scopes, a.Challenge, a.State, s.now().Add(consentTTL).Unix(), a.RefreshAllowed); err != nil {
		oauthError(w, "server_error")
		return
	}
	source := client.Source
	if strings.HasPrefix(client.ID, "https://") {
		source = client.ID
	}
	s.renderConsent(w, r, p, consentData{
		Action: "/authorize", Request: id, Client: client.display(), Source: source,
		Agent: q.Get("agent_name"),
	}, a.Scopes, q.Get("workspace"))
}

func (s *Server) renderConsent(w http.ResponseWriter, r *http.Request, p identity.Principal, page consentData, requested, workspace string) {
	memberships, err := s.memberships(r.Context(), p.ID)
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	page.CSRF = p.CSRF
	var canAdmin, canWrite bool
	for _, m := range memberships {
		page.Workspaces = append(page.Workspaces, choice{Name: m.Workspace, Selected: m.Workspace == workspace || len(memberships) == 1})
		canAdmin = canAdmin || m.Role == "owner"
		canWrite = canWrite || m.Role == "owner" || m.Role == "member"
	}
	for _, scope := range strings.Fields(requested) {
		if (scope == "admin" && !canAdmin) || (scope != "admin" && scope != "state:read" && !canWrite) {
			continue
		}
		page.Scopes = append(page.Scopes, choice{Name: scope, Selected: scope != "admin"})
	}
	_ = consentTemplate.ExecuteTemplate(w, "page", page)
}

// callback redirects a GET /authorize request that fails validation. No form
// was submitted, so form-action does not apply to the redirect.
func (s *Server) callback(w http.ResponseWriter, r *http.Request, redirect, state, code, failure string) {
	u, err := s.callbackURL(redirect, state, code, failure)
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

// returnToClient answers a submitted consent form with a page that navigates
// to the client callback. See returnTemplate.
func (s *Server) returnToClient(w http.ResponseWriter, redirect, state, code, failure string) {
	u, err := s.callbackURL(redirect, state, code, failure)
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	page := returnPage{
		Title: "Approved", URL: u.String(), Host: u.Host,
		Message: "Worktrail approved this client. Returning you to it now.",
	}
	if failure != "" {
		page.Title = "Denied"
		page.Message = "You denied this client access to Worktrail. Returning you to it now."
	}
	renderReturn(w, http.StatusOK, page)
}

func (s *Server) callbackURL(redirect, state, code, failure string) (*url.URL, error) {
	u, err := url.Parse(redirect)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Del("code")
	q.Del("error")
	q.Del("error_description")
	q.Del("state")
	q.Set("iss", s.issuer)
	if failure != "" {
		q.Set("error", failure)
	} else {
		q.Set("code", code)
	}
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	return u, nil
}

type approval struct {
	Name       string
	Scopes     string
	Workspaces []string
}

func submittedApproval(f url.Values, requested string) (approval, bool) {
	a := approval{Name: strings.TrimSpace(f.Get("agent_name")), Workspaces: f["workspace"]}
	if a.Name == "" || len(a.Name) > 100 || !utf8.ValidString(a.Name) ||
		strings.IndexFunc(a.Name, unicode.IsControl) >= 0 || len(f["scope"]) == 0 ||
		len(a.Workspaces) == 0 || len(a.Workspaces) > 100 {
		return a, false
	}
	var ok bool
	a.Scopes, ok = scopes(strings.Join(f["scope"], " "))
	if !ok {
		return a, false
	}
	for _, scope := range strings.Fields(a.Scopes) {
		if !hasScope(requested, scope) {
			return a, false
		}
	}
	for i, workspace := range a.Workspaces {
		if workspace == "" || slices.Contains(a.Workspaces[:i], workspace) {
			return a, false
		}
	}
	return a, true
}

func (s *Server) consent(w http.ResponseWriter, r *http.Request) {
	securePage(w)
	f, p, ok := s.humanForm(w, r, "workspace", "scope")
	if !ok {
		return
	}
	action := f.Get("action")
	if action != "approve" && action != "deny" {
		oauthError(w, "invalid_request")
		return
	}
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	defer tx.Rollback()
	var a authorization
	err = tx.QueryRowContext(ctx, s.sql(`DELETE FROM qw_oauth_authorizations
		WHERE id=? AND user_id=? AND expires>? RETURNING user_id,client_id,redirect,resource,scopes,challenge,state,refresh_allowed`),
		digest(f.Get("request")), p.ID, s.now().Unix()).
		Scan(&a.User, &a.Client, &a.Redirect, &a.Resource, &a.Scopes, &a.Challenge, &a.State, &a.RefreshAllowed)
	if errors.Is(err, sql.ErrNoRows) {
		// Usually a second click on Approve or Deny after the first one already
		// succeeded, or a consent page left open past its expiry.
		renderReturn(w, http.StatusBadRequest, returnPage{
			Title:   "This request was already used",
			Message: "This approval request has already been answered or has expired. If you just approved it, return to your client; there is nothing more to do here. Otherwise, start the connection again from your client to get a new request.",
		})
		return
	}
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	if action == "deny" {
		if tx.Commit() != nil {
			oauthError(w, "server_error")
			return
		}
		s.returnToClient(w, a.Redirect, a.State, "", "access_denied")
		return
	}
	grant, ok := submittedApproval(f, a.Scopes)
	if !ok {
		http.Error(w, "Choose permitted workspaces, scopes and an agent name.", http.StatusBadRequest)
		return
	}
	family, err := s.createFamily(ctx, tx, a.User, a.Client, a.Resource, a.RefreshAllowed, s.now().Add(refreshTTL).Unix(), grant)
	if errors.Is(err, ErrForbidden) {
		http.Error(w, "The selected scopes require permission in every chosen workspace.", http.StatusForbidden)
		return
	}
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	code, err := randomValue("cmn_c_")
	if err == nil {
		_, err = tx.ExecContext(ctx, s.sql(`INSERT INTO qw_oauth_codes (hash,family,client_id,redirect,resource,challenge,expires)
			VALUES (?,?,?,?,?,?,?)`), digest(code), family, a.Client, a.Redirect, a.Resource, a.Challenge, s.now().Add(codeTTL).Unix())
	}
	if err != nil || tx.Commit() != nil {
		oauthError(w, "server_error")
		return
	}
	s.returnToClient(w, a.Redirect, a.State, code, "")
}

func (s *Server) createFamily(ctx context.Context, tx *sql.Tx, user, client, resource string, refreshAllowed int, expires int64, a approval) (string, error) {
	agent, err := randomValue("ag_")
	if err != nil {
		return "", err
	}
	err = tx.QueryRowContext(ctx, s.sql(`INSERT INTO qw_oauth_agents (id,user_id,name) VALUES (?,?,?)
		ON CONFLICT (user_id,name) DO UPDATE SET name=excluded.name RETURNING id`), agent, user, a.Name).Scan(&agent)
	if err != nil {
		return "", err
	}
	family, err := randomValue("family_")
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, s.sql(`INSERT INTO qw_oauth_families
		(id,agent_id,client_id,resource,scopes,expires,refresh_allowed) VALUES (?,?,?,?,?,?,?)`),
		family, agent, client, resource, a.Scopes, expires, refreshAllowed); err != nil {
		return "", err
	}
	for _, workspace := range a.Workspaces {
		query := `INSERT INTO qw_oauth_workspaces (family,workspace)
			SELECT ?,workspace FROM qw_oauth_members WHERE workspace=? AND user_id=?`
		if hasScope(a.Scopes, "admin") {
			query += " AND role='owner'"
		} else if a.Scopes != "state:read" {
			query += " AND role IN ('owner','member')"
		}
		result, err := tx.ExecContext(ctx, s.sql(query), family, workspace, user)
		if err != nil {
			return "", err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return "", err
		}
		if n != 1 {
			return "", ErrForbidden
		}
	}
	return family, nil
}
