package auth

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type tokenResponse struct {
	AccessToken  string   `json:"access_token"`
	RefreshToken string   `json:"refresh_token,omitempty"`
	TokenType    string   `json:"token_type"`
	ExpiresIn    int64    `json:"expires_in"`
	Scope        string   `json:"scope"`
	AgentID      string   `json:"agent_id"`
	AgentName    string   `json:"agent_name"`
	Workspaces   []string `json:"workspaces"`
}

type grantFamily struct {
	ID, Agent, Name, User, Scopes string
	Expires                       int64
	RefreshAllowed                int
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	f, ok := form(w, r)
	if !ok {
		return
	}
	if f.Get("client_id") == "" || r.Header.Get("Authorization") != "" ||
		f.Has("client_secret") || f.Has("client_assertion") {
		oauthError(w, "invalid_client")
		return
	}
	typ := f.Get("grant_type")
	if typ != "authorization_code" && typ != deviceGrant && typ != "refresh_token" {
		oauthError(w, "unsupported_grant_type")
		return
	}
	if !s.matchesResource(f.Get("resource")) {
		oauthError(w, "invalid_target")
		return
	}
	var response tokenResponse
	var failure string
	switch typ {
	case "authorization_code":
		response, failure = s.exchangeCode(r.Context(), f)
	case deviceGrant:
		response, failure = s.exchangeDevice(r.Context(), f)
	case "refresh_token":
		response, failure = s.exchangeRefresh(r.Context(), f)
	}
	if failure != "" {
		oauthError(w, failure)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) exchangeCode(ctx context.Context, f url.Values) (tokenResponse, string) {
	var empty tokenResponse
	code := f.Get("code")
	challenge := challengeFor(f.Get("code_verifier"))
	if !validOpaque(code, "cmn_c_") || challenge == "" || f.Get("redirect_uri") == "" {
		return empty, "invalid_grant"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return empty, "server_error"
	}
	defer tx.Rollback()
	now := s.now().Unix()
	var family string
	err = tx.QueryRowContext(ctx, s.sql(`UPDATE qw_oauth_codes SET used=?
		WHERE hash=? AND client_id=? AND redirect=? AND resource=? AND challenge=? AND expires>? AND used=0
		RETURNING family`),
		now, digest(code), f.Get("client_id"), f.Get("redirect_uri"), s.resource, challenge, now).Scan(&family)
	if errors.Is(err, sql.ErrNoRows) {
		// A replay with all the original binding parameters exposes a stolen or
		// duplicated authorization code. Retire any tokens it already minted.
		_, err := tx.ExecContext(ctx, s.sql(`UPDATE qw_oauth_families SET revoked=? WHERE revoked=0 AND id=(
			SELECT family FROM qw_oauth_codes WHERE hash=? AND client_id=? AND redirect=?
			AND resource=? AND challenge=? AND expires>? AND used>0)`),
			now, digest(code), f.Get("client_id"), f.Get("redirect_uri"), s.resource, challenge, now)
		if err != nil || tx.Commit() != nil {
			return empty, "server_error"
		}
		return empty, "invalid_grant"
	}
	if err != nil {
		return empty, "server_error"
	}
	return s.finishExchange(ctx, tx, family, f.Get("client_id"), now, "", true)
}

func (s *Server) exchangeDevice(ctx context.Context, f url.Values) (tokenResponse, string) {
	var empty tokenResponse
	code := f.Get("device_code")
	if !validOpaque(code, "cmn_d_") {
		return empty, "invalid_grant"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return empty, "server_error"
	}
	defer tx.Rollback()
	now := s.now().Unix()
	var state, family string
	var expires, next, interval int64
	// Acquire the device row's write lock before checking its polling state so
	// simultaneous pollers and browser decisions share a single order.
	err = tx.QueryRowContext(ctx, s.sql(`UPDATE qw_oauth_devices SET next_poll=next_poll
		WHERE hash=? AND client_id=? AND resource=? RETURNING status,family,expires,next_poll,interval_sec`),
		digest(code), f.Get("client_id"), s.resource).Scan(&state, &family, &expires, &next, &interval)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return empty, "invalid_grant"
	case err != nil:
		return empty, "server_error"
	case expires <= now:
		return empty, "expired_token"
	case state == "denied":
		return empty, "access_denied"
	case state == "used":
		return empty, "invalid_grant"
	}
	if state == "pending" || now < next {
		failure := "authorization_pending"
		if now < next {
			if interval < int64(deviceTTL/time.Second) {
				interval += 5
			}
			failure = "slow_down"
		}
		_, err := tx.ExecContext(ctx, s.sql(`UPDATE qw_oauth_devices SET next_poll=?, interval_sec=? WHERE hash=?`),
			now+interval, interval, digest(code))
		if err != nil || tx.Commit() != nil {
			return empty, "server_error"
		}
		return empty, failure
	}
	if state != "approved" || family == "" {
		return empty, "server_error"
	}
	if _, err := tx.ExecContext(ctx, s.sql(`UPDATE qw_oauth_devices SET status='used' WHERE hash=?`), digest(code)); err != nil {
		return empty, "server_error"
	}
	return s.finishExchange(ctx, tx, family, f.Get("client_id"), now, "", true)
}

func (s *Server) exchangeRefresh(ctx context.Context, f url.Values) (tokenResponse, string) {
	var empty tokenResponse
	refresh := f.Get("refresh_token")
	if !validOpaque(refresh, "cmn_r_") {
		return empty, "invalid_grant"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return empty, "server_error"
	}
	defer tx.Rollback()
	now := s.now().Unix()
	hash := digest(refresh)
	var family string
	err = tx.QueryRowContext(ctx, s.sql(`UPDATE qw_oauth_families SET revoked=revoked
		WHERE id=(SELECT family FROM qw_oauth_tokens WHERE hash=? AND kind='refresh')
		AND client_id=? AND resource=? AND expires>? AND revoked=0 RETURNING id`),
		hash, f.Get("client_id"), s.resource, now).Scan(&family)
	if errors.Is(err, sql.ErrNoRows) {
		return empty, "invalid_grant"
	}
	if err != nil {
		return empty, "server_error"
	}
	var expires, used int64
	err = tx.QueryRowContext(ctx, s.sql(`SELECT expires,used FROM qw_oauth_tokens WHERE hash=?`), hash).Scan(&expires, &used)
	if err != nil {
		return empty, "server_error"
	}
	if used != 0 {
		_, err := tx.ExecContext(ctx, s.sql(`UPDATE qw_oauth_families SET revoked=? WHERE id=?`), now, family)
		if err != nil || tx.Commit() != nil {
			return empty, "server_error"
		}
		return empty, "invalid_grant"
	}
	if expires <= now {
		return empty, "invalid_grant"
	}
	if _, err := tx.ExecContext(ctx, s.sql(`UPDATE qw_oauth_tokens SET used=? WHERE hash=?`), now, hash); err != nil {
		return empty, "server_error"
	}
	return s.finishExchange(ctx, tx, family, f.Get("client_id"), now, f.Get("scope"), false)
}

// finishExchange issues tokens for a grant. A first sign-in (replace) retires
// the agent's older sign-ins that it fully covers; refreshes leave them alone.
func (s *Server) finishExchange(ctx context.Context, tx *sql.Tx, family, client string, now int64, requested string, replace bool) (tokenResponse, string) {
	var response tokenResponse
	var grant grantFamily
	err := tx.QueryRowContext(ctx, s.sql(`SELECT f.id,a.id,a.name,a.user_id,f.scopes,f.expires,f.refresh_allowed
		FROM qw_oauth_families f JOIN qw_oauth_agents a ON a.id=f.agent_id
		WHERE f.id=? AND f.client_id=? AND f.resource=? AND f.expires>? AND f.revoked=0`),
		family, client, s.resource, now).Scan(&grant.ID, &grant.Agent, &grant.Name, &grant.User, &grant.Scopes, &grant.Expires, &grant.RefreshAllowed)
	if errors.Is(err, sql.ErrNoRows) {
		return response, "invalid_grant"
	}
	if err != nil {
		return response, "server_error"
	}
	if requested != "" && requested != grant.Scopes {
		return response, "invalid_scope"
	}
	workspaces, err := s.activeWorkspaces(ctx, tx, grant.ID, grant.User, grant.Scopes)
	if err != nil {
		return response, "server_error"
	}
	if len(workspaces) == 0 {
		return response, "invalid_grant"
	}
	if replace {
		// Signing in again as the same agent replaces its earlier sign-ins, so
		// a reconnected client doesn't leave a second live grant behind. Only
		// grants whose workspaces this one covers are retired, and API tokens
		// stay independent.
		if _, err := tx.ExecContext(ctx, s.sql(`UPDATE qw_oauth_families SET revoked=?
			WHERE agent_id=? AND id<>? AND revoked=0 AND resource=? AND client_id<>?
			AND NOT EXISTS (SELECT 1 FROM qw_oauth_workspaces w WHERE w.family=qw_oauth_families.id
				AND w.workspace NOT IN (SELECT workspace FROM qw_oauth_workspaces WHERE family=?))`),
			now, grant.Agent, grant.ID, s.resource, apiTokenClient, grant.ID); err != nil {
			return response, "server_error"
		}
	}
	exp := min(now+int64(accessTTL/time.Second), grant.Expires)
	access, err := s.issue(ctx, tx, family, "access", "cmn_a_", exp)
	if err != nil {
		return response, "server_error"
	}
	var refresh string
	if grant.RefreshAllowed != 0 {
		refresh, err = s.issue(ctx, tx, family, "refresh", "cmn_r_", grant.Expires)
		if err != nil {
			return response, "server_error"
		}
	}
	if err = tx.Commit(); err != nil {
		return response, "server_error"
	}
	return tokenResponse{
		AccessToken: access, RefreshToken: refresh, TokenType: "Bearer", ExpiresIn: exp - now,
		Scope: grant.Scopes, AgentID: grant.Agent, AgentName: grant.Name, Workspaces: workspaces,
	}, ""
}

func (s *Server) activeWorkspaces(ctx context.Context, tx *sql.Tx, family, user, scopes string) ([]string, error) {
	query := `SELECT w.workspace, m.role FROM qw_oauth_workspaces w
		JOIN qw_oauth_members m ON w.workspace=m.workspace
		WHERE w.family=? AND m.user_id=? ORDER BY w.workspace`
	rows, err := tx.QueryContext(ctx, s.sql(query), family, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []string
	for rows.Next() {
		var workspace, role string
		if err := rows.Scan(&workspace, &role); err != nil {
			return nil, err
		}
		var permitted bool
		for _, scope := range strings.Fields(scopes) {
			permitted = permitted || roleAllows(role, scope)
		}
		if permitted {
			all = append(all, workspace)
		}
	}
	return all, rows.Err()
}

func (s *Server) issue(ctx context.Context, tx *sql.Tx, family, kind, prefix string, expiry int64) (string, error) {
	token, err := randomValue(prefix)
	if err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, s.sql(`INSERT INTO qw_oauth_tokens (hash,family,kind,expires) VALUES (?,?,?,?)`),
		digest(token), family, kind, expiry)
	return token, err
}

func validOpaque(token, prefix string) bool {
	raw, ok := strings.CutPrefix(token, prefix)
	return ok && validChallenge(raw)
}

func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request) {
	f, ok := form(w, r)
	if !ok {
		return
	}
	if f.Get("client_id") == "" || r.Header.Get("Authorization") != "" ||
		f.Has("client_secret") || f.Has("client_assertion") || f.Get("token") == "" {
		oauthError(w, "invalid_request")
		return
	}
	value := f.Get("token")
	if validOpaque(value, "cmn_a_") || validOpaque(value, "cmn_r_") {
		_, err := s.db.ExecContext(r.Context(), s.sql(`UPDATE qw_oauth_families SET revoked=?
			WHERE id=(SELECT family FROM qw_oauth_tokens WHERE hash=?) AND client_id=? AND resource=? AND revoked=0`),
			s.now().Unix(), digest(value), f.Get("client_id"), s.resource)
		if err != nil {
			oauthError(w, "server_error")
			return
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}
