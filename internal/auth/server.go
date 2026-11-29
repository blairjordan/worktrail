package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/blairjordan/worktrail/internal/identity"
)

const (
	deviceGrant  = "urn:ietf:params:oauth:grant-type:device_code"
	cliClient    = "worktrail-cli"
	accessTTL    = time.Hour
	refreshTTL   = 30 * 24 * time.Hour
	deviceTTL    = 10 * time.Minute
	consentTTL   = 10 * time.Minute
	codeTTL      = 2 * time.Minute
	pollInterval = 5
)

var (
	ErrUnauthorized = errors.New("valid bearer token required")
	ErrForbidden    = errors.New("grant does not authorize this action")
	supportedScopes = []string{"state:read", "state:write", "handoff:send", "handoff:receive", "admin"}
)

type humanIdentity interface {
	Authenticate(*http.Request) (identity.Principal, bool)
	CheckCSRF(*http.Request) bool
}

type Server struct {
	db       *sql.DB
	postgres bool
	issuer   string
	resource string
	humans   humanIdentity
	now      func() time.Time

	rateMu sync.Mutex
	rate   map[string]window
}

type window struct {
	until int64
	count int
}

const schema = `
CREATE TABLE IF NOT EXISTS qw_oauth_workspace_names (
	name TEXT PRIMARY KEY
);
CREATE TABLE IF NOT EXISTS qw_oauth_members (
	workspace TEXT NOT NULL, user_id TEXT NOT NULL, role TEXT NOT NULL,
	PRIMARY KEY (workspace, user_id)
);
CREATE INDEX IF NOT EXISTS qw_oauth_members_user ON qw_oauth_members (user_id,workspace);
CREATE TABLE IF NOT EXISTS qw_oauth_clients (
	id TEXT PRIMARY KEY, name TEXT NOT NULL, source TEXT NOT NULL, redirects TEXT NOT NULL,
	grants TEXT NOT NULL, application TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS qw_oauth_agents (
	id TEXT PRIMARY KEY, user_id TEXT NOT NULL, name TEXT NOT NULL,
	last_used BIGINT NOT NULL DEFAULT 0, last_ip TEXT NOT NULL DEFAULT '',
	UNIQUE (user_id, name)
);
CREATE TABLE IF NOT EXISTS qw_oauth_authorizations (
	id TEXT PRIMARY KEY, user_id TEXT NOT NULL, client_id TEXT NOT NULL,
	redirect TEXT NOT NULL, resource TEXT NOT NULL, scopes TEXT NOT NULL,
	challenge TEXT NOT NULL, state TEXT NOT NULL, expires BIGINT NOT NULL,
	refresh_allowed BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS qw_oauth_codes (
	hash TEXT PRIMARY KEY, family TEXT NOT NULL, client_id TEXT NOT NULL,
	redirect TEXT NOT NULL, resource TEXT NOT NULL, challenge TEXT NOT NULL,
	expires BIGINT NOT NULL, used BIGINT NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS qw_oauth_devices (
	hash TEXT PRIMARY KEY, user_hash TEXT NOT NULL UNIQUE, client_id TEXT NOT NULL,
	resource TEXT NOT NULL, scopes TEXT NOT NULL, workspace TEXT NOT NULL, agent_name TEXT NOT NULL,
	expires BIGINT NOT NULL, next_poll BIGINT NOT NULL, interval_sec BIGINT NOT NULL,
	status TEXT NOT NULL DEFAULT 'pending', family TEXT NOT NULL DEFAULT '',
	refresh_allowed BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS qw_oauth_families (
	id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, client_id TEXT NOT NULL,
	resource TEXT NOT NULL, scopes TEXT NOT NULL, expires BIGINT NOT NULL,
	revoked BIGINT NOT NULL DEFAULT 0, refresh_allowed BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS qw_oauth_families_agent ON qw_oauth_families (agent_id);
CREATE TABLE IF NOT EXISTS qw_oauth_workspaces (
	family TEXT NOT NULL, workspace TEXT NOT NULL,
	PRIMARY KEY (family, workspace)
);
CREATE INDEX IF NOT EXISTS qw_oauth_workspaces_workspace ON qw_oauth_workspaces (workspace,family);
CREATE TABLE IF NOT EXISTS qw_oauth_tokens (
	hash TEXT PRIMARY KEY, family TEXT NOT NULL, kind TEXT NOT NULL,
	expires BIGINT NOT NULL, used BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS qw_oauth_tokens_family ON qw_oauth_tokens (family);
`

func New(db *sql.DB, dialect, issuer string) (*Server, error) {
	u, err := url.Parse(issuer)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") || u.RawPath != "" ||
		(u.Scheme != "https" && !(u.Scheme == "http" && localHost(u.Hostname()))) {
		return nil, errors.New("OAuth issuer must be an HTTPS origin or a local HTTP development origin")
	}
	if db == nil || (dialect != "sqlite" && dialect != "postgres") {
		return nil, errors.New("OAuth requires a SQLite or Postgres database")
	}
	s := &Server{db: db, postgres: dialect == "postgres", issuer: strings.TrimSuffix(issuer, "/"), now: time.Now, rate: make(map[string]window)}
	s.resource = s.issuer + "/mcp"
	for _, statement := range strings.Split(schema, ";") {
		if strings.TrimSpace(statement) == "" {
			continue
		}
		if _, err := s.db.Exec(statement); err != nil {
			return nil, fmt.Errorf("initialize OAuth storage: %w", err)
		}
	}
	return s, nil
}

func localHost(host string) bool {
	ip := net.ParseIP(host)
	return strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback())
}

func (s *Server) SetIdentity(humans humanIdentity) {
	s.humans = humans
}

func (s *Server) ResourceMetadataURL() string {
	return s.issuer + "/.well-known/oauth-protected-resource/mcp"
}

func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", s.resourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", s.resourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.serverMetadata)
	mux.HandleFunc("POST /register", s.registerClient)
	mux.HandleFunc("GET /authorize", s.authorize)
	mux.HandleFunc("POST /authorize", s.consent)
	mux.HandleFunc("POST /device_authorization", s.deviceAuthorization)
	mux.HandleFunc("GET /device", s.devicePage)
	mux.HandleFunc("POST /device", s.deviceConsent)
	mux.HandleFunc("POST /token", s.token)
	mux.HandleFunc("POST /revoke", s.revokeToken)
	mux.HandleFunc("GET /agents", s.agentPage)
	mux.HandleFunc("POST /agents", s.agentPage)
}

func (s *Server) resourceMetadata(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"resource": s.resource, "authorization_servers": []string{s.issuer},
		"bearer_methods_supported": []string{"header"}, "scopes_supported": supportedScopes,
	})
}

func (s *Server) serverMetadata(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer": s.issuer, "authorization_endpoint": s.issuer + "/authorize",
		"token_endpoint": s.issuer + "/token", "registration_endpoint": s.issuer + "/register",
		"device_authorization_endpoint": s.issuer + "/device_authorization",
		"revocation_endpoint":           s.issuer + "/revoke", "scopes_supported": supportedScopes,
		"response_types_supported": []string{"code"}, "response_modes_supported": []string{"query"},
		"grant_types_supported":                      []string{"authorization_code", "refresh_token", deviceGrant},
		"token_endpoint_auth_methods_supported":      []string{"none"},
		"revocation_endpoint_auth_methods_supported": []string{"none"},
		"code_challenge_methods_supported":           []string{"S256"},
		"client_id_metadata_document_supported":      true, "authorization_response_iss_parameter_supported": true,
	})
}

func (s *Server) sql(query string) string {
	if !s.postgres {
		return query
	}
	parts := strings.Split(query, "?")
	var result strings.Builder
	result.WriteString(parts[0])
	for i, part := range parts[1:] {
		fmt.Fprintf(&result, "$%d%s", i+1, part)
	}
	return result.String()
}

func (s *Server) AddMember(ctx context.Context, workspace, userID, role string) error {
	if !validWorkspace(workspace) || userID == "" || (role != "owner" && role != "member" && role != "viewer") {
		return errors.New("workspace, user and valid membership role are required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, s.sql(`INSERT INTO qw_oauth_workspace_names (name) VALUES (?) ON CONFLICT DO NOTHING`), workspace); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.sql(`INSERT INTO qw_oauth_members (workspace,user_id,role) VALUES (?,?,?)
		ON CONFLICT (workspace,user_id) DO UPDATE SET role=excluded.role`), workspace, userID, role); err != nil {
		return err
	}
	return tx.Commit()
}

type membership struct {
	Workspace string
	Role      string
}

func (s *Server) memberships(ctx context.Context, userID string) ([]membership, error) {
	rows, err := s.db.QueryContext(ctx, s.sql(`SELECT workspace,role FROM qw_oauth_members WHERE user_id=? ORDER BY workspace`), userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []membership
	for rows.Next() {
		var m membership
		if err := rows.Scan(&m.Workspace, &m.Role); err != nil {
			return nil, err
		}
		all = append(all, m)
	}
	return all, rows.Err()
}

func randomValue(prefix string) (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(buf), nil
}

func digest(value string) string {
	d := sha256.Sum256([]byte(value))
	return hex.EncodeToString(d[:])
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func oauthError(w http.ResponseWriter, code string) {
	status := http.StatusBadRequest
	switch code {
	case "server_error":
		status = http.StatusInternalServerError
	case "temporarily_unavailable":
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]string{"error": code})
}

func form(w http.ResponseWriter, r *http.Request, multi ...string) (url.Values, bool) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/x-www-form-urlencoded" || r.URL.RawQuery != "" {
		oauthError(w, "invalid_request")
		return nil, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		oauthError(w, "invalid_request")
		return nil, false
	}
	for key, values := range r.PostForm {
		if len(values) != 1 && !slices.Contains(multi, key) {
			oauthError(w, "invalid_request")
			return nil, false
		}
	}
	return r.PostForm, true
}

func scopes(raw string) (string, bool) {
	if raw == "" {
		raw = "state:read"
	}
	var result []string
	for _, scope := range strings.Split(raw, " ") {
		if !slices.Contains(supportedScopes, scope) || slices.Contains(result, scope) {
			return "", false
		}
		result = append(result, scope)
	}
	return strings.Join(result, " "), true
}

func hasScope(set, scope string) bool {
	return slices.Contains(strings.Fields(set), scope)
}

func remoteIP(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err == nil && net.ParseIP(host) != nil {
		return host
	}
	if net.ParseIP(addr) != nil {
		return addr
	}
	return ""
}

func (s *Server) allow(key string, max int, period time.Duration) bool {
	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	now := s.now().Unix()
	entry := s.rate[key]
	if entry.until <= now {
		if len(s.rate) >= 4096 {
			for k, candidate := range s.rate {
				if candidate.until <= now {
					delete(s.rate, k)
				}
			}
			if len(s.rate) >= 4096 {
				return false
			}
		}
		entry = window{until: now + int64(period/time.Second)}
	}
	if entry.count >= max {
		return false
	}
	entry.count++
	s.rate[key] = entry
	return true
}
