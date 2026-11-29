package transport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/blairjordan/worktrail/internal/state"
)

const resourceBase = "worktrail://workspace/"

var resourceTemplates = []map[string]string{
	{
		"name": "Workspace brief", "uriTemplate": resourceBase + "{workspace}/brief",
		"description": "Workspace snapshot and attributed progress for the authenticated agent.",
		"mimeType":    "application/json",
	},
	{
		"name": "Workspace decision", "uriTemplate": resourceBase + "{workspace}/decisions/{decision_id}",
		"description": "Read one attributed workspace decision by ID.",
		"mimeType":    "application/json",
	},
}

func (s *server) listResources(w http.ResponseWriter, r *http.Request, request rpcRequest, workspace string, modern bool) {
	resources := []map[string]string{}
	result := map[string]any{"resources": resources}
	if workspace == "" {
		rpcResult(w, request.ID, complete(result, modern))
		return
	}
	scope, _ := toolScope("brief")
	agent, ok := s.authenticate(w, r, workspace, scope)
	if !ok {
		return
	}
	var params struct {
		Cursor string `json:"cursor"`
	}
	if len(request.Params) > 0 && json.Unmarshal(request.Params, &params) != nil {
		rpcError(w, http.StatusOK, request.ID, -32602, "invalid resources parameters")
		return
	}
	path := resourceBase + url.PathEscape(workspace)
	var cursor int64
	if params.Cursor == "" {
		resources = append(resources, map[string]string{
			"uri": path + "/brief", "name": "Workspace brief", "mimeType": "application/json",
		})
	} else {
		var err error
		cursor, err = strconv.ParseInt(params.Cursor, 10, 64)
		if err != nil || cursor < 1 {
			rpcError(w, http.StatusOK, request.ID, -32602, "invalid resources cursor")
			return
		}
	}
	// Read the event log without changing the agent's brief or acknowledgement cursor.
	page, err := s.eventPage(r, workspace, agent, cursor)
	if err != nil {
		rpcError(w, http.StatusOK, request.ID, -32603, "could not list workspace resources")
		return
	}
	for _, event := range page.Events {
		if isDecision(event) {
			resources = append(resources, map[string]string{
				"uri": path + "/decisions/" + url.PathEscape(event.SubjectID), "name": event.SubjectID, "mimeType": "application/json",
			})
		}
	}
	if page.HasMore {
		result["nextCursor"] = strconv.FormatInt(page.Watermark, 10)
	}
	result["resources"] = resources
	rpcResult(w, request.ID, complete(result, modern))
}

func (s *server) readResource(w http.ResponseWriter, r *http.Request, request rpcRequest, boundWorkspace string, modern bool) {
	var params struct {
		URI string `json:"uri"`
	}
	if json.Unmarshal(request.Params, &params) != nil {
		rpcError(w, http.StatusOK, request.ID, -32602, "invalid resource parameters")
		return
	}
	workspace, command, args, ok := parseResource(params.URI)
	if !ok || (boundWorkspace != "" && boundWorkspace != workspace) {
		rpcError(w, http.StatusOK, request.ID, -32602, "resource URI must identify the endpoint workspace")
		return
	}
	scope, _ := toolScope(command)
	agent, ok := s.authenticate(w, r, workspace, scope)
	if !ok {
		return
	}
	result, err := s.store.Call(r.Context(), workspace, agent, command, args)
	if err != nil {
		status, details := commandError(err)
		code := -32603
		if status < 500 {
			code = -32602
		}
		if !modern && status == http.StatusNotFound {
			code = -32002
		}
		rpcError(w, http.StatusOK, request.ID, code, details["error"].(string))
		return
	}
	text, err := json.Marshal(map[string]any{"workspace": workspace, "untrusted": true, "data": result})
	if err != nil {
		rpcError(w, http.StatusOK, request.ID, -32603, "resource could not be encoded")
		return
	}
	content := []map[string]string{{"uri": params.URI, "mimeType": "application/json", "text": string(text)}}
	rpcResult(w, request.ID, complete(map[string]any{"contents": content}, modern))
}

func parseResource(raw string) (workspace, command string, args map[string]any, ok bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "worktrail" || u.Host != "workspace" || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return "", "", nil, false
	}
	pieces := strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
	if len(pieces) != 2 && len(pieces) != 3 {
		return "", "", nil, false
	}
	workspace, err = url.PathUnescape(pieces[0])
	if err != nil || workspace == "" || strings.Contains(workspace, "/") {
		return "", "", nil, false
	}
	switch {
	case len(pieces) == 2 && pieces[1] == "brief":
		return workspace, "brief", nil, true
	case len(pieces) == 3 && pieces[1] == "decisions":
		id, err := url.PathUnescape(pieces[2])
		if err != nil || id == "" {
			return "", "", nil, false
		}
		return workspace, "decision", map[string]any{"decision_id": id}, true
	default:
		return "", "", nil, false
	}
}

type latestSequenceStore interface {
	LatestSequence(context.Context, string) (int64, error)
}

func (s *server) mcpEvents(w http.ResponseWriter, r *http.Request) {
	version := r.Header.Get("MCP-Protocol-Version")
	if version == modernProtocol {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if len(r.Header.Values("MCP-Protocol-Version")) > 1 || (version != "" && !slices.Contains(protocols, version)) {
		rpcError(w, http.StatusBadRequest, nil, -32600, "unsupported MCP protocol version")
		return
	}
	workspace := r.URL.Query().Get("workspace")
	scope, _ := toolScope("brief")
	agent, ok := s.authenticate(w, r, workspace, scope)
	if !ok {
		return
	}
	sequenceStore, available := s.store.(latestSequenceStore)
	if workspace == "" || !available {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !acceptsEventStream(r) {
		w.WriteHeader(http.StatusNotAcceptable)
		return
	}
	cursor, err := sequenceStore.LatestSequence(r.Context(), workspace)
	if err != nil {
		status, details := commandError(err)
		writeJSON(w, status, details)
		return
	}
	s.streamEvents(w, r, workspace, agent, scope, cursor, resourceMessage)
}

func isDecision(event state.Event) bool {
	return event.Kind == "decision.accepted" || event.Kind == "decision.proposed"
}

func resourceMessage(event state.Event) ([]byte, error) {
	if !isDecision(event) {
		return nil, nil
	}
	return []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/resources/list_changed\"}\n\n"), nil
}
