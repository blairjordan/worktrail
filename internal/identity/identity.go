package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

const (
	flowLifetime    = 5 * time.Minute
	sessionLifetime = 12 * time.Hour
	inviteLifetime  = 24 * time.Hour
)

type Principal struct {
	ID    string
	Owner bool
	CSRF  string
}

// Service owns passkeys, enrollment, and browser sessions for one public origin.
type Service struct {
	db              *sql.DB
	dialect         string
	origin          string
	secure          bool
	webauthn        *webauthn.WebAuthn
	now             func() time.Time
	provisionOwner  func(context.Context, string) error
	provisionInvite func(context.Context, string, string, string) error
	authorizeInvite func(context.Context, string, string) error
}

func New(ctx context.Context, db *sql.DB, dialect, publicURL string) (*Service, error) {
	if db == nil || (dialect != "sqlite" && dialect != "postgres") {
		return nil, errors.New("identity requires a SQLite or Postgres database")
	}
	u, err := url.Parse(publicURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("identity requires a public origin without a path")
	}
	hostname := strings.ToLower(u.Hostname())
	secure := u.Scheme == "https"
	if net.ParseIP(hostname) != nil {
		return nil, errors.New("passkeys require a hostname such as localhost")
	}
	if !secure && (u.Scheme != "http" || hostname != "localhost") {
		return nil, errors.New("identity requires HTTPS except on localhost")
	}
	host := strings.ToLower(u.Host)
	if (secure && u.Port() == "443") || (!secure && u.Port() == "80") {
		host = hostname
	}
	origin := u.Scheme + "://" + host
	requireResident := true
	timeout := webauthn.TimeoutConfig{Enforce: true, Timeout: flowLifetime}
	wa, err := webauthn.New(&webauthn.Config{
		RPID:          hostname,
		RPDisplayName: "Worktrail",
		RPOrigins:     []string{origin},
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			RequireResidentKey: &requireResident,
			ResidentKey:        "required",
			UserVerification:   protocol.VerificationRequired,
		},
		Timeouts: webauthn.TimeoutsConfig{Registration: timeout, Login: timeout},
	})
	if err != nil {
		return nil, fmt.Errorf("configure passkeys: %w", err)
	}
	s := &Service{db: db, dialect: dialect, origin: origin, secure: secure, webauthn: wa, now: time.Now}
	for _, statement := range schema {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return nil, fmt.Errorf("initialize identity storage: %w", err)
		}
	}
	return s, nil
}

// Provisioners run after the passkey is verified and before the user can sign in.
// They must accept retries for the same user ID, including concurrent calls.
func (s *Service) SetOwnerProvisioner(provision func(context.Context, string) error) {
	s.provisionOwner = provision
}

func (s *Service) SetInviteProvisioner(provision func(context.Context, string, string, string) error) {
	s.provisionInvite = provision
}

// SetInviteAuthorizer is required to enable invitations. It checks ownership of the target workspace.
func (s *Service) SetInviteAuthorizer(authorize func(context.Context, string, string) error) {
	s.authorizeInvite = authorize
}

func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /setup", s.setupPage)
	mux.HandleFunc("GET /invite", s.invitePage)
	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("GET /account", s.accountPage)
	mux.HandleFunc("POST /account/invite", s.issueInvite)
	mux.HandleFunc("POST /logout", s.logout)
	mux.HandleFunc("POST /identity/setup/begin", s.beginEnrollment(true))
	mux.HandleFunc("POST /identity/setup/finish", s.finishEnrollment(true))
	mux.HandleFunc("POST /identity/invite/begin", s.beginEnrollment(false))
	mux.HandleFunc("POST /identity/invite/finish", s.finishEnrollment(false))
	mux.HandleFunc("POST /identity/login/begin", s.beginLogin)
	mux.HandleFunc("POST /identity/login/finish", s.finishLogin)
	mux.HandleFunc("GET /identity/passkey.js", s.javascript)
}

// PrepareSetup issues a setup link while enrollment is pending. Restarting the
// service invalidates unused setup links without changing the pending owner ID.
func (s *Service) PrepareSetup(ctx context.Context) (string, error) {
	secret := opaqueSecret()
	id := opaqueSecret()
	var result string
	err := s.db.QueryRowContext(ctx, s.query(`
		INSERT INTO identity_enrollments(slot, token_hash, user_id, display_name, workspace, role, owner, expires_at, consumed)
		VALUES ('owner', $1, $2, 'Owner', '', '', true, $3, false)
		ON CONFLICT(slot) DO UPDATE SET token_hash = excluded.token_hash, expires_at = excluded.expires_at
		WHERE identity_enrollments.consumed = false
		RETURNING user_id`), digest(secret), id, s.now().Add(inviteLifetime).Unix()).Scan(&result)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("prepare owner setup: %w", err)
	}
	return s.origin + "/setup#" + secret, nil
}

func (s *Service) Authenticate(r *http.Request) (Principal, bool) {
	token := s.cookieValue(r, "session")
	if token == "" {
		return Principal{}, false
	}
	var p Principal
	err := s.db.QueryRowContext(r.Context(), s.query(`
		SELECT u.id, u.owner, x.csrf FROM identity_sessions x
		JOIN identity_users u ON u.id = x.user_id
		WHERE x.token_hash = $1 AND x.expires_at > $2`), digest(token), s.now().Unix()).Scan(&p.ID, &p.Owner, &p.CSRF)
	return p, err == nil
}

func (s *Service) CheckCSRF(r *http.Request) bool {
	if !s.sameOrigin(r) {
		return false
	}
	p, ok := s.Authenticate(r)
	if !ok {
		return false
	}
	token := r.Header.Get("X-CSRF-Token")
	if token == "" {
		if err := r.ParseForm(); err != nil {
			return false
		}
		token = r.PostForm.Get("csrf")
	}
	return subtle.ConstantTimeCompare([]byte(p.CSRF), []byte(token)) == 1
}

func (s *Service) sameOrigin(r *http.Request) bool {
	values := r.Header.Values("Origin")
	return len(values) == 1 && values[0] == s.origin
}

func (s *Service) cookieName(name string) string {
	if s.secure {
		return "__Host-worktrail-" + name
	}
	return "worktrail-" + name
}

func (s *Service) cookieValue(r *http.Request, name string) string {
	cookie, err := r.Cookie(s.cookieName(name))
	if err != nil || !validSecret(cookie.Value) {
		return ""
	}
	return cookie.Value
}

func (s *Service) writeCookie(w http.ResponseWriter, name, value string, age time.Duration, site http.SameSite) {
	http.SetCookie(w, &http.Cookie{
		Name: s.cookieName(name), Value: value, Path: "/", Secure: s.secure,
		HttpOnly: true, SameSite: site, MaxAge: int(age.Seconds()),
	})
}

func opaqueSecret() string {
	var value [32]byte
	// crypto/rand.Read fills the slice or terminates the process.
	rand.Read(value[:])
	return base64.RawURLEncoding.EncodeToString(value[:])
}

func validSecret(value string) bool {
	if len(value) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return err == nil && len(decoded) == 32
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

var sqliteParams = strings.NewReplacer("$1", "?1", "$2", "?2", "$3", "?3", "$4", "?4", "$5", "?5", "$6", "?6", "$7", "?7", "$8", "?8")

func (s *Service) query(q string) string {
	if s.dialect == "sqlite" {
		return sqliteParams.Replace(q)
	}
	return q
}

func returnPath(raw string) string {
	u, err := url.ParseRequestURI(raw)
	if err != nil || !strings.HasPrefix(raw, "/") || u.Host != "" || u.IsAbs() || u.Fragment != "" ||
		strings.HasPrefix(u.Path, "//") || strings.ContainsAny(u.Path, "\\#\r\n\x00") {
		return "/"
	}
	return u.RequestURI()
}

var schema = []string{
	`CREATE TABLE IF NOT EXISTS identity_users (
		id TEXT PRIMARY KEY, display_name TEXT NOT NULL, owner BOOLEAN NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS identity_passkeys (
		id TEXT PRIMARY KEY, user_id TEXT NOT NULL REFERENCES identity_users(id), credential TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS identity_enrollments (
		slot TEXT PRIMARY KEY, token_hash TEXT NOT NULL UNIQUE, user_id TEXT NOT NULL UNIQUE,
		display_name TEXT NOT NULL, workspace TEXT NOT NULL, role TEXT NOT NULL,
		owner BOOLEAN NOT NULL, expires_at BIGINT NOT NULL, consumed BOOLEAN NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS identity_ceremonies (
		token_hash TEXT PRIMARY KEY, kind TEXT NOT NULL, session_data TEXT NOT NULL,
		enrollment TEXT NOT NULL, return_path TEXT NOT NULL, expires_at BIGINT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS identity_sessions (
		token_hash TEXT PRIMARY KEY, user_id TEXT NOT NULL REFERENCES identity_users(id),
		csrf TEXT NOT NULL, expires_at BIGINT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS identity_ceremonies_expiration ON identity_ceremonies(expires_at)`,
	`CREATE INDEX IF NOT EXISTS identity_sessions_expiration ON identity_sessions(expires_at)`,
}
