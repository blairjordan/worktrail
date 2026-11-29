package identity

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
)

const maxPasskeyRequest = 128 * 1024

type user struct {
	id          string
	name        string
	credentials []webauthn.Credential
}

func (u user) WebAuthnID() []byte {
	raw, _ := base64.RawURLEncoding.DecodeString(u.id)
	return raw
}
func (u user) WebAuthnName() string                       { return u.name }
func (u user) WebAuthnDisplayName() string                { return u.name }
func (u user) WebAuthnCredentials() []webauthn.Credential { return u.credentials }

type enrollment struct {
	user
	workspace string
	role      string
	owner     bool
}

func (s *Service) pendingEnrollment(ctx context.Context, tokenHash string, owner bool) (enrollment, error) {
	var e enrollment
	err := s.db.QueryRowContext(ctx, s.query(`
		SELECT user_id, display_name, workspace, role FROM identity_enrollments
		WHERE token_hash = $1 AND owner = $2 AND consumed = false AND expires_at > $3`),
		tokenHash, owner, s.now().Unix()).Scan(&e.id, &e.name, &e.workspace, &e.role)
	e.owner = owner
	return e, err
}

type ceremony struct {
	session        webauthn.SessionData
	enrollmentHash string
	returnTo       string
}

func (s *Service) saveCeremony(w http.ResponseWriter, r *http.Request, kind string, c ceremony) error {
	ctx := r.Context()
	body, err := json.Marshal(c.session)
	if err != nil {
		return err
	}
	now := s.now()
	if _, err = s.db.ExecContext(ctx, s.query(`
		DELETE FROM identity_ceremonies WHERE expires_at <= $1 OR token_hash = $2`),
		now.Unix(), digest(s.cookieValue(r, "flow"))); err != nil {
		return err
	}
	token := opaqueSecret()
	if _, err = s.db.ExecContext(ctx, s.query(`
		INSERT INTO identity_ceremonies(token_hash,kind,session_data,enrollment,return_path,expires_at)
		VALUES ($1,$2,$3,$4,$5,$6)`), digest(token), kind, string(body), c.enrollmentHash,
		c.returnTo, now.Add(flowLifetime).Unix()); err != nil {
		return err
	}
	s.writeCookie(w, "flow", token, flowLifetime, http.SameSiteStrictMode)
	return nil
}

func (s *Service) takeCeremony(w http.ResponseWriter, r *http.Request, kind string) (ceremony, error) {
	var c ceremony
	token := s.cookieValue(r, "flow")
	if token == "" {
		return c, sql.ErrNoRows
	}
	var data string
	err := s.db.QueryRowContext(r.Context(), s.query(`
		DELETE FROM identity_ceremonies
		WHERE token_hash = $1 AND kind = $2 AND expires_at > $3
		RETURNING session_data,enrollment,return_path`), digest(token), kind, s.now().Unix()).
		Scan(&data, &c.enrollmentHash, &c.returnTo)
	if err != nil {
		return c, err
	}
	s.writeCookie(w, "flow", "", -time.Second, http.SameSiteStrictMode)
	return c, json.Unmarshal([]byte(data), &c.session)
}

func (s *Service) beginEnrollment(owner bool) http.HandlerFunc {
	kind := "invite"
	if owner {
		kind = "setup"
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.allowJSON(w, r) {
			return
		}
		var req struct {
			Token string `json:"token"`
		}
		if err := decodeJSON(r, &req); err != nil || !validSecret(req.Token) {
			http.Error(w, "Setup or invite code is missing or invalid.", http.StatusBadRequest)
			return
		}
		tokenHash := digest(req.Token)
		e, err := s.pendingEnrollment(r.Context(), tokenHash, owner)
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "This link has expired or has already been used.", http.StatusGone)
			return
		}
		if err != nil {
			internalFailure(w)
			return
		}
		options, session, err := s.webauthn.BeginRegistration(e.user)
		if err != nil || s.saveCeremony(w, r, kind, ceremony{session: *session, enrollmentHash: tokenHash}) != nil {
			internalFailure(w)
			return
		}
		writeJSON(w, options)
	}
}

func (s *Service) finishEnrollment(owner bool) http.HandlerFunc {
	kind := "invite"
	if owner {
		kind = "setup"
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.allowJSON(w, r) {
			return
		}
		c, err := s.takeCeremony(w, r, kind)
		if err != nil {
			ceremonyFailure(w, err)
			return
		}
		ctx := r.Context()
		e, err := s.pendingEnrollment(ctx, c.enrollmentHash, owner)
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "This link has expired or has already been used.", http.StatusGone)
			return
		}
		if err != nil {
			internalFailure(w)
			return
		}
		key, err := s.webauthn.FinishRegistration(e.user, c.session, r)
		if err != nil {
			http.Error(w, "The passkey could not be registered. Start again.", http.StatusBadRequest)
			return
		}
		if e.owner {
			if s.provisionOwner == nil || s.provisionOwner(ctx, e.id) != nil {
				internalFailure(w)
				return
			}
		} else if s.provisionInvite == nil || s.provisionInvite(ctx, e.id, e.workspace, e.role) != nil {
			internalFailure(w)
			return
		}
		session, err := s.completeEnrollment(ctx, e, c.enrollmentHash, key, s.cookieValue(r, "session"))
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "This link has expired or has already been used.", http.StatusGone)
			return
		}
		if err != nil {
			internalFailure(w)
			return
		}
		s.writeCookie(w, "session", session, sessionLifetime, http.SameSiteLaxMode)
		writeJSON(w, map[string]string{"redirect": "/"})
	}
}

func (s *Service) completeEnrollment(ctx context.Context, e enrollment, enrollmentHash string, credential *webauthn.Credential, oldSession string) (string, error) {
	body, err := json.Marshal(credential)
	if err != nil {
		return "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRowContext(ctx, s.query(`
		UPDATE identity_enrollments SET consumed = true
		WHERE token_hash = $1 AND user_id = $2 AND expires_at > $3 AND consumed = false
		RETURNING user_id`), enrollmentHash, e.id, s.now().Unix()).Scan(&id)
	if err != nil {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, s.query(`
		INSERT INTO identity_users(id,display_name,owner) VALUES ($1,$2,$3)`), e.id, e.name, e.owner); err != nil {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, s.query(`
		INSERT INTO identity_passkeys(id,user_id,credential) VALUES ($1,$2,$3)`),
		base64.RawURLEncoding.EncodeToString(credential.ID), e.id, string(body)); err != nil {
		return "", err
	}
	token, err := s.createSession(ctx, tx, e.id, oldSession)
	if err != nil {
		return "", err
	}
	return token, tx.Commit()
}

func (s *Service) beginLogin(w http.ResponseWriter, r *http.Request) {
	if !s.allowJSON(w, r) {
		return
	}
	var req struct {
		ReturnTo string `json:"return_to"`
	}
	if err := decodeJSON(r, &req); err != nil {
		http.Error(w, "Invalid request.", http.StatusBadRequest)
		return
	}
	options, session, err := s.webauthn.BeginDiscoverableLogin()
	if err != nil || s.saveCeremony(w, r, "login", ceremony{session: *session, returnTo: returnPath(req.ReturnTo)}) != nil {
		internalFailure(w)
		return
	}
	writeJSON(w, options)
}

func (s *Service) finishLogin(w http.ResponseWriter, r *http.Request) {
	if !s.allowJSON(w, r) {
		return
	}
	c, err := s.takeCeremony(w, r, "login")
	if err != nil {
		ceremonyFailure(w, err)
		return
	}
	ctx := r.Context()
	var stored string
	u, key, err := s.webauthn.FinishPasskeyLogin(func(rawID, userHandle []byte) (webauthn.User, error) {
		var candidate user
		candidate.id = base64.RawURLEncoding.EncodeToString(userHandle)
		err := s.db.QueryRowContext(ctx, s.query(`
			SELECT u.display_name, p.credential FROM identity_passkeys p
			JOIN identity_users u ON u.id = p.user_id
			WHERE p.id = $1 AND u.id = $2`), base64.RawURLEncoding.EncodeToString(rawID), candidate.id).
			Scan(&candidate.name, &stored)
		if err != nil {
			return nil, err
		}
		var key webauthn.Credential
		if err := json.Unmarshal([]byte(stored), &key); err != nil {
			return nil, err
		}
		if !bytes.Equal(rawID, key.ID) {
			return nil, errors.New("credential ID differs from its index")
		}
		candidate.credentials = []webauthn.Credential{key}
		return candidate, nil
	}, c.session, r)
	if err != nil || key.Authenticator.CloneWarning {
		http.Error(w, "Passkey sign-in failed.", http.StatusUnauthorized)
		return
	}
	userID := base64.RawURLEncoding.EncodeToString(u.WebAuthnID())
	token, err := s.completeLogin(ctx, userID, key, stored, s.cookieValue(r, "session"))
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "The passkey changed during sign-in. Start again.", http.StatusConflict)
		return
	}
	if err != nil {
		internalFailure(w)
		return
	}
	s.writeCookie(w, "session", token, sessionLifetime, http.SameSiteLaxMode)
	writeJSON(w, map[string]string{"redirect": returnPath(c.returnTo)})
}

func (s *Service) completeLogin(ctx context.Context, userID string, key *webauthn.Credential, previous, oldSession string) (string, error) {
	data, err := json.Marshal(key)
	if err != nil {
		return "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRowContext(ctx, s.query(`
		UPDATE identity_passkeys SET credential = $1
		WHERE id = $2 AND user_id = $3 AND credential = $4
		RETURNING id`), string(data), base64.RawURLEncoding.EncodeToString(key.ID), userID, previous).Scan(&id)
	if err != nil {
		return "", err
	}
	token, err := s.createSession(ctx, tx, userID, oldSession)
	if err != nil {
		return "", err
	}
	return token, tx.Commit()
}

func (s *Service) createSession(ctx context.Context, tx *sql.Tx, userID, oldSession string) (string, error) {
	now := s.now()
	if _, err := tx.ExecContext(ctx, s.query(`
		DELETE FROM identity_sessions WHERE expires_at <= $1 OR token_hash = $2`),
		now.Unix(), digest(oldSession)); err != nil {
		return "", err
	}
	token := opaqueSecret()
	_, err := tx.ExecContext(ctx, s.query(`
		INSERT INTO identity_sessions(token_hash,user_id,csrf,expires_at) VALUES ($1,$2,$3,$4)`),
		digest(token), userID, opaqueSecret(), now.Add(sessionLifetime).Unix())
	return token, err
}

func (s *Service) allowJSON(w http.ResponseWriter, r *http.Request) bool {
	secureHeaders(w)
	if !s.sameOrigin(r) {
		http.Error(w, "Origin rejected.", http.StatusForbidden)
		return false
	}
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		http.Error(w, "Send an application/json request.", http.StatusUnsupportedMediaType)
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPasskeyRequest)
	return true
}

func decodeJSON(r *http.Request, value any) error {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(value); err != nil {
		return err
	}
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		return fmt.Errorf("expected a single JSON object")
	}
	return nil
}

func ceremonyFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "The passkey request expired. Start again.", http.StatusBadRequest)
		return
	}
	internalFailure(w)
}

func internalFailure(w http.ResponseWriter) {
	http.Error(w, "The server could not complete the request. Try again.", http.StatusInternalServerError)
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(value)
}
