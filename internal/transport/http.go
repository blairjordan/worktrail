// Package transport adapts Worktrail's command boundary to HTTP clients.
package transport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/blairjordan/worktrail/internal/auth"
	"github.com/blairjordan/worktrail/internal/state"
)

const maxBodyBytes = 256 << 10

type commandStore interface {
	Call(context.Context, string, string, string, map[string]any) (any, error)
}

type authenticator interface {
	Authenticate(*http.Request, string, string) (string, error)
	ResourceMetadataURL() string
}

type agentManager interface {
	ListAgents(*http.Request, string) ([]auth.Agent, error)
	RevokeAgent(*http.Request, string, string) error
}

type server struct {
	store  commandStore
	auth   authenticator
	origin string
}

func Register(mux *http.ServeMux, store *state.Store, identity *auth.Server, issuer string) {
	register(mux, store, identity, issuer)
}

func register(mux *http.ServeMux, store commandStore, identity authenticator, issuer string) {
	publicURL, _ := url.Parse(issuer)
	s := &server{store: store, auth: identity}
	if publicURL != nil && publicURL.Host != "" {
		s.origin = publicURL.Scheme + "://" + publicURL.Host
	}
	mux.HandleFunc("POST /v1/tools/{name}", s.protectOrigin(s.rest))
	mux.HandleFunc("GET /v1/events", s.protectOrigin(s.events))
	mux.HandleFunc("/mcp", s.protectOrigin(s.mcp))
	if agents, ok := identity.(agentManager); ok {
		mux.HandleFunc("GET /v1/agents", s.protectOrigin(s.listAgents(agents)))
		mux.HandleFunc("DELETE /v1/agents/{agent_id}", s.protectOrigin(s.revokeAgent(agents)))
	}
	mux.HandleFunc("GET /{$}", s.board)
	mux.HandleFunc("GET /board", s.board)
	mux.HandleFunc("GET /board.js", s.boardScript)
	mux.HandleFunc("GET /board.css", s.boardStyle)
}

func (s *server) protectOrigin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Worktrail-Content-Trust", "untrusted")
		if origins := r.Header.Values("Origin"); len(origins) != 0 {
			if len(origins) != 1 || s.origin == "" || !strings.EqualFold(origins[0], s.origin) {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "origin is not allowed"})
				return
			}
		}
		next(w, r)
	}
}

func (s *server) authenticate(w http.ResponseWriter, r *http.Request, workspace, scope string) (string, bool) {
	agent, err := s.auth.Authenticate(r, workspace, scope)
	if err != nil {
		s.writeAuthError(w, err)
		return "", false
	}
	return agent, true
}

func (s *server) writeAuthError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, auth.ErrUnauthorized):
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+s.auth.ResourceMetadataURL()+`"`)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "a valid bearer token is required"})
	case errors.Is(err, auth.ErrForbidden):
		w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope"`)
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "access is denied for this workspace or tool"})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "authentication is unavailable"})
	}
}

func (s *server) listAgents(agents agentManager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		result, err := agents.ListAgents(r, r.URL.Query().Get("workspace"))
		if err != nil {
			s.writeAuthError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}
}

func (s *server) revokeAgent(agents agentManager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := agents.RevokeAgent(r, r.URL.Query().Get("workspace"), r.PathValue("agent_id")); err != nil {
			s.writeAuthError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *server) rest(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Workspace string         `json:"workspace"`
		Arguments map[string]any `json:"arguments"`
	}
	if status, message := readJSON(w, r, &request); status != 0 {
		writeJSON(w, status, map[string]any{"error": message})
		return
	}
	if strings.TrimSpace(request.Workspace) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "workspace is required"})
		return
	}
	tool := r.PathValue("name")
	scope, exists := state.Tools[tool]
	if !exists {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown tool"})
		return
	}
	agent, ok := s.authenticate(w, r, request.Workspace, scope)
	if !ok {
		return
	}
	result, err := s.store.Call(r.Context(), request.Workspace, agent, tool, request.Arguments)
	if err != nil {
		status, details := commandError(err)
		writeJSON(w, status, details)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func commandError(err error) (int, map[string]any) {
	status := state.Status(err)
	details := map[string]any{"error": "workspace operation failed"}
	var fault *state.Error
	if errors.As(err, &fault) && status < 500 {
		details["error"] = fault.Message
		if fault.Current != nil {
			details["current"] = fault.Current
		}
	}
	return status, details
}

func readJSON(w http.ResponseWriter, r *http.Request, value any) (int, string) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return http.StatusUnsupportedMediaType, "Content-Type must be application/json"
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	decoder.UseNumber()
	err = decoder.Decode(value)
	if err == nil {
		var extra json.RawMessage
		err = decoder.Decode(&extra)
		if errors.Is(err, io.EOF) {
			return 0, ""
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return http.StatusRequestEntityTooLarge, "request body is too large"
	}
	return http.StatusBadRequest, "request body must contain a single valid JSON value"
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
