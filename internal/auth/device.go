package auth

import (
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/blairjordan/worktrail/internal/ui"
)

const userCodeAlphabet = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"

var userCodes = base32.NewEncoding(userCodeAlphabet).WithPadding(base32.NoPadding)

func userCode() (string, error) {
	data := make([]byte, 5)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return userCodes.EncodeToString(data), nil
}

func canonicalUserCode(code string) string {
	code = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(code), "-", ""))
	if len(code) != 8 {
		return ""
	}
	for _, c := range code {
		if !strings.ContainsRune(userCodeAlphabet, c) {
			return ""
		}
	}
	return code
}

func (s *Server) deviceAuthorization(w http.ResponseWriter, r *http.Request) {
	f, ok := form(w, r)
	if !ok {
		return
	}
	if !s.allow("device-create:"+remoteIP(r.RemoteAddr), 40, time.Minute) {
		oauthError(w, "temporarily_unavailable")
		return
	}
	client, err := s.client(r.Context(), f.Get("client_id"), remoteIP(r.RemoteAddr), true)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !client.grants(deviceGrant)) {
		oauthError(w, "invalid_client")
		return
	}
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	if !s.matchesResource(f.Get("resource")) {
		oauthError(w, "invalid_target")
		return
	}
	scope, ok := scopes(f.Get("scope"))
	if !ok {
		oauthError(w, "invalid_scope")
		return
	}
	now := s.now()
	code, err := randomValue("cmn_d_")
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	user, err := userCode()
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	refreshAllowed := 0
	if client.grants("refresh_token") {
		refreshAllowed = 1
	}
	result, err := s.db.ExecContext(r.Context(), s.sql(`INSERT INTO qw_oauth_devices
		(hash,user_hash,client_id,resource,scopes,workspace,agent_name,expires,next_poll,interval_sec,refresh_allowed)
		VALUES (?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT (user_hash) DO NOTHING`),
		digest(code), digest(user), client.ID, s.resource, scope, f.Get("workspace"), f.Get("agent_name"),
		now.Add(deviceTTL).Unix(), now.Add(pollInterval*time.Second).Unix(), pollInterval, refreshAllowed)
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		oauthError(w, "temporarily_unavailable")
		return
	}
	value := user[:4] + "-" + user[4:]
	verification := s.issuer + "/device"
	writeJSON(w, http.StatusOK, map[string]any{
		"device_code": code, "user_code": value,
		"verification_uri": verification, "verification_uri_complete": verification + "?user_code=" + url.QueryEscape(value),
		"expires_in": int(deviceTTL / time.Second), "interval": pollInterval,
	})
}

var browserDeviceTemplate = ui.Page("device", `
{{define "title"}}Connect a device{{end}}
{{define "layout"}}narrow{{end}}
{{define "content"}}
<div class="card">
<div class="card-header"><h1>Connect a device</h1><p>Enter the code your device shows.</p></div>
<div class="card-content">
<form method="post" action="/device">
<input type="hidden" name="csrf" value="{{.}}">
<div class="field"><label for="user-code">Device code</label><input id="user-code" class="mono" type="text" name="user_code" maxlength="9" autocomplete="off" placeholder="ABCD-EFGH" required></div>
<button name="action" value="lookup" class="btn-block mt-6">Continue</button></form>
</div></div>
{{end}}`)

func (s *Server) devicePage(w http.ResponseWriter, r *http.Request) {
	securePage(w)
	p, ok := s.human(w, r)
	if !ok {
		return
	}
	code := r.URL.Query().Get("user_code")
	if code == "" {
		_ = browserDeviceTemplate.ExecuteTemplate(w, "page", p.CSRF)
		return
	}
	s.deviceLookup(w, r, code)
}

func (s *Server) deviceLookup(w http.ResponseWriter, r *http.Request, input string) {
	p, ok := s.human(w, r)
	if !ok {
		return
	}
	if !s.allow("device-lookup:"+p.ID, 20, 10*time.Minute) {
		oauthError(w, "temporarily_unavailable")
		return
	}
	code := canonicalUserCode(input)
	if code == "" {
		http.Error(w, "The device code is invalid or expired.", http.StatusBadRequest)
		return
	}
	var clientID, requested, workspace, agent string
	err := s.db.QueryRowContext(r.Context(), s.sql(`SELECT client_id,scopes,workspace,agent_name FROM qw_oauth_devices
		WHERE user_hash=? AND status='pending' AND expires>?`), digest(code), s.now().Unix()).
		Scan(&clientID, &requested, &workspace, &agent)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "The device code is invalid or expired.", http.StatusBadRequest)
		return
	}
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	client, err := s.client(r.Context(), clientID, remoteIP(r.RemoteAddr), true)
	if err != nil {
		oauthError(w, "invalid_client")
		return
	}
	source := client.Source
	if strings.HasPrefix(client.ID, "https://") {
		source = client.ID
	}
	value := code[:4] + "-" + code[4:]
	s.renderConsent(w, r, p, consentData{
		Action: "/device", Request: value, Client: client.display(), Source: source,
		Agent: agent, DeviceCode: value,
	}, requested, workspace)
}

func (s *Server) deviceConsent(w http.ResponseWriter, r *http.Request) {
	securePage(w)
	f, p, ok := s.humanForm(w, r, "workspace", "scope")
	if !ok {
		return
	}
	action := f.Get("action")
	if action == "lookup" {
		s.deviceLookup(w, r, f.Get("user_code"))
		return
	}
	if action != "approve" && action != "deny" {
		oauthError(w, "invalid_request")
		return
	}
	if !s.allow("device-approve:"+p.ID, 30, 10*time.Minute) {
		oauthError(w, "temporarily_unavailable")
		return
	}
	code := canonicalUserCode(f.Get("request"))
	if code == "" {
		oauthError(w, "invalid_request")
		return
	}
	status := "approved"
	if action == "deny" {
		status = "denied"
	}
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	defer tx.Rollback()
	var client, resource, requested string
	var refreshAllowed int
	err = tx.QueryRowContext(ctx, s.sql(`UPDATE qw_oauth_devices SET status=?
		WHERE user_hash=? AND expires>? AND status='pending' RETURNING client_id,resource,scopes,refresh_allowed`),
		status, digest(code), s.now().Unix()).Scan(&client, &resource, &requested, &refreshAllowed)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "The device code is invalid or expired.", http.StatusBadRequest)
		return
	}
	if err != nil {
		oauthError(w, "server_error")
		return
	}
	if action == "approve" {
		a, ok := submittedApproval(f, requested)
		if !ok {
			http.Error(w, "Choose permitted workspaces, scopes and an agent name.", http.StatusBadRequest)
			return
		}
		family, err := s.createFamily(ctx, tx, p.ID, client, resource, refreshAllowed, s.now().Add(refreshTTL).Unix(), a)
		if errors.Is(err, ErrForbidden) {
			http.Error(w, "The selected scopes require permission in every chosen workspace.", http.StatusForbidden)
			return
		}
		if err != nil {
			oauthError(w, "server_error")
			return
		}
		if _, err := tx.ExecContext(ctx, s.sql(`UPDATE qw_oauth_devices SET family=? WHERE user_hash=?`), family, digest(code)); err != nil {
			oauthError(w, "server_error")
			return
		}
	}
	if err := tx.Commit(); err != nil {
		oauthError(w, "server_error")
		return
	}
	if action == "approve" {
		_, _ = w.Write([]byte("<!doctype html><meta charset=utf-8><title>Device connected</title><h1>Device connected</h1><p>Return to your device to continue.</p>"))
	} else {
		_, _ = w.Write([]byte("<!doctype html><meta charset=utf-8><title>Device denied</title><h1>Device denied</h1>"))
	}
}
