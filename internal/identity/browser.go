package identity

import (
	_ "embed"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var (
	//go:embed passkey.js
	passkeyScript []byte
	//go:embed browser.html
	browserHTML     string
	browserTemplate = template.Must(template.New("identity").Parse(browserHTML))
)

type page struct {
	Title       string
	Description string
	Action      string
	Mode        string
	ReturnTo    string
	CSRF        string
	CanInvite   bool
	InviteLink  string
	Failure     string
}

func secureHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
}

func servePage(w http.ResponseWriter, p page, status int) {
	secureHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	browserTemplate.Execute(w, p)
}

func (s *Service) setupPage(w http.ResponseWriter, _ *http.Request) {
	servePage(w, page{
		Title:       "Set up Worktrail",
		Description: "Create a passkey for the server owner account.",
		Action:      "Create owner passkey",
		Mode:        "setup",
	}, http.StatusOK)
}

func (s *Service) invitePage(w http.ResponseWriter, _ *http.Request) {
	servePage(w, page{
		Title:       "Accept an invitation",
		Description: "Create a passkey to join your workspace.",
		Action:      "Create passkey",
		Mode:        "invite",
	}, http.StatusOK)
}

func (s *Service) loginPage(w http.ResponseWriter, r *http.Request) {
	servePage(w, page{
		Title:    "Sign in to Worktrail",
		Action:   "Sign in with a passkey",
		Mode:     "login",
		ReturnTo: returnPath(r.URL.Query().Get("return_to")),
	}, http.StatusOK)
}

func (s *Service) accountPage(w http.ResponseWriter, r *http.Request) {
	p, ok := s.Authenticate(r)
	if !ok {
		secureHeaders(w)
		http.Redirect(w, r, "/login?return_to="+url.QueryEscape("/account"), http.StatusSeeOther)
		return
	}
	servePage(w, s.account(p), http.StatusOK)
}

func (s *Service) account(p Principal) page {
	return page{Title: "Account", CSRF: p.CSRF, CanInvite: p.Owner && s.provisionInvite != nil && s.authorizeInvite != nil}
}

func (s *Service) issueInvite(w http.ResponseWriter, r *http.Request) {
	secureHeaders(w)
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	p, ok := s.Authenticate(r)
	if !ok || !p.Owner || s.provisionInvite == nil || s.authorizeInvite == nil || !s.CheckCSRF(r) {
		http.Error(w, "Access denied.", http.StatusForbidden)
		return
	}
	pg := s.account(p)
	name := strings.TrimSpace(r.PostFormValue("name"))
	workspace := strings.TrimSpace(r.PostFormValue("workspace"))
	if name == "" || workspace == "" || len(name) > 128 || len(workspace) > 128 {
		pg.Failure = "Enter a display name and workspace ID, each up to 128 bytes."
		servePage(w, pg, http.StatusBadRequest)
		return
	}
	if s.authorizeInvite(r.Context(), p.ID, workspace) != nil {
		pg.Failure = "This account cannot issue an invitation for that workspace."
		servePage(w, pg, http.StatusForbidden)
		return
	}
	if _, err := s.db.ExecContext(r.Context(), s.query(`
		DELETE FROM identity_enrollments WHERE owner = false AND (expires_at <= $1 OR consumed = true)`),
		s.now().Unix()); err != nil {
		internalFailure(w)
		return
	}
	secret := opaqueSecret()
	userID := opaqueSecret()
	if _, err := s.db.ExecContext(r.Context(), s.query(`
		INSERT INTO identity_enrollments(slot,token_hash,user_id,display_name,workspace,role,owner,expires_at,consumed)
		VALUES ($1,$2,$1,$3,$4,'member',false,$5,false)`),
		userID, digest(secret), name, workspace, s.now().Add(inviteLifetime).Unix()); err != nil {
		internalFailure(w)
		return
	}
	pg.InviteLink = s.origin + "/invite#" + secret
	servePage(w, pg, http.StatusCreated)
}

func (s *Service) logout(w http.ResponseWriter, r *http.Request) {
	secureHeaders(w)
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if !s.CheckCSRF(r) {
		http.Error(w, "Access denied.", http.StatusForbidden)
		return
	}
	token := s.cookieValue(r, "session")
	if token == "" {
		http.Error(w, "Access denied.", http.StatusForbidden)
		return
	}
	if _, err := s.db.ExecContext(r.Context(), s.query(`DELETE FROM identity_sessions WHERE token_hash = $1`), digest(token)); err != nil {
		internalFailure(w)
		return
	}
	s.writeCookie(w, "session", "", -time.Second, http.SameSiteLaxMode)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Service) javascript(w http.ResponseWriter, _ *http.Request) {
	secureHeaders(w)
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Write(passkeyScript)
}
