package transport

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blairjordan/worktrail/internal/auth"
	"github.com/blairjordan/worktrail/internal/state"
	"github.com/blairjordan/worktrail/internal/testhttp"
)

type fakeIdentity struct{ revoked atomic.Bool }

func (a *fakeIdentity) ResourceMetadataURL() string {
	return "https://board.example/.well-known/oauth-protected-resource/mcp"
}

func (a *fakeIdentity) Authenticate(r *http.Request, workspace, scope string) (string, error) {
	if a.revoked.Load() || r.Header.Get("Authorization") != "Bearer synthetic" {
		return "", auth.ErrUnauthorized
	}
	if workspace != "" && workspace != "team" || scope == "admin" {
		return "", auth.ErrForbidden
	}
	return "authenticated-agent", nil
}

func (a *fakeIdentity) ListAgents(r *http.Request, workspace string) ([]auth.Agent, error) {
	agent, err := a.Authenticate(r, workspace, "")
	if err != nil {
		return nil, err
	}
	return []auth.Agent{{ID: agent, Active: true}}, nil
}

func (a *fakeIdentity) RevokeAgent(r *http.Request, workspace, target string) error {
	agent, err := a.Authenticate(r, workspace, "")
	if err != nil {
		return err
	}
	if agent != target {
		return auth.ErrForbidden
	}
	a.revoked.Store(true)
	return nil
}

type toolFunc func(context.Context, string, string, string, map[string]any) (any, error)

func (f toolFunc) Call(ctx context.Context, workspace, agent, tool string, args map[string]any) (any, error) {
	return f(ctx, workspace, agent, tool, args)
}

func muxFor(store commandStore, identity authenticator) *http.ServeMux {
	mux := http.NewServeMux()
	register(mux, store, identity, "https://board.example")
	return mux
}

func postJSON(mux http.Handler, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer synthetic")
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	writer := httptest.NewRecorder()
	mux.ServeHTTP(writer, request)
	return writer
}

func TestRESTChecksOriginScopeAndWorkspace(t *testing.T) {
	calls := 0
	store := toolFunc(func(_ context.Context, workspace, agent, tool string, args map[string]any) (any, error) {
		calls++
		if workspace != "team" || agent != "authenticated-agent" || tool != "note" {
			t.Errorf("unexpected call %q %q %q", workspace, agent, tool)
		}
		if args["body_md"] != "shared text" {
			t.Errorf("unexpected arguments: %v", args)
		}
		return state.Event{Agent: agent, Workspace: workspace, Seq: 1}, nil
	})
	mux := muxFor(store, &fakeIdentity{})
	body := `{"workspace":"team","agent":"spoof","arguments":{"body_md":"shared text"}}`
	tests := []struct {
		name, tool, body string
		headers          map[string]string
		status           int
	}{
		{"unauthenticated progress", "report_progress", body, map[string]string{"Authorization": ""}, 401},
		{"progress in another workspace", "report_progress", `{"workspace":"other"}`, nil, 403},
		{"no credentials", "note", body, map[string]string{"Authorization": ""}, 401},
		{"cross origin", "note", body, map[string]string{"Origin": "https://evil.example"}, 403},
		{"opaque origin", "note", body, map[string]string{"Origin": "null"}, 403},
		{"other workspace", "note", `{"workspace":"other"}`, nil, 403},
		{"missing scope", "redact", body, nil, 403},
		{"trailing data", "note", body + body, nil, 400},
		{"oversized", "note", `{"workspace":"team","arguments":{"body_md":"` + strings.Repeat("a", maxBodyBytes) + `"}}`, nil, 413},
		{"same origin", "note", body, map[string]string{"Origin": "https://board.example"}, 200},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			response := postJSON(mux, "/v1/tools/"+tc.tool, tc.body, tc.headers)
			if response.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", response.Code, tc.status, response.Body)
			}
			if tc.status == 401 && !strings.Contains(response.Header().Get("WWW-Authenticate"), "oauth-protected-resource") {
				t.Fatal("missing protected-resource challenge")
			}
		})
	}
	if calls != 1 {
		t.Fatalf("command called %d times", calls)
	}
}

func TestAgentManagementRoutes(t *testing.T) {
	identity := &fakeIdentity{}
	mux := muxFor(nil, identity)
	for _, tc := range []struct {
		method, route string
		status        int
	}{
		{http.MethodGet, "/v1/agents?workspace=team", http.StatusOK},
		{http.MethodDelete, "/v1/agents/other?workspace=team", http.StatusForbidden},
		{http.MethodDelete, "/v1/agents/authenticated-agent?workspace=team", http.StatusNoContent},
		{http.MethodGet, "/v1/agents?workspace=team", http.StatusUnauthorized},
	} {
		request := httptest.NewRequest(tc.method, tc.route, nil)
		request.Header.Set("Authorization", "Bearer synthetic")
		writer := httptest.NewRecorder()
		mux.ServeHTTP(writer, request)
		if writer.Code != tc.status || (tc.status == http.StatusNoContent && writer.Body.Len() != 0) {
			t.Fatalf("%s %s: %d %s", tc.method, tc.route, writer.Code, writer.Body)
		}
	}
}

func TestRESTSanitizesInternalErrorsAndReturnsConflictCurrent(t *testing.T) {
	store := toolFunc(func(_ context.Context, _, _, tool string, _ map[string]any) (any, error) {
		if tool == "task_claim" {
			return nil, &state.Error{StatusCode: 409, Message: "task changed", Current: &state.Record{ID: "task-one"}}
		}
		return nil, errors.New("synthetic sensitive database error")
	})
	mux := muxFor(store, &fakeIdentity{})
	claim := postJSON(mux, "/v1/tools/task_claim", `{"workspace":"team"}`, nil)
	if claim.Code != 409 || !strings.Contains(claim.Body.String(), "task-one") {
		t.Fatalf("conflict response: %d %s", claim.Code, claim.Body)
	}
	fault := postJSON(mux, "/v1/tools/brief", `{"workspace":"team"}`, nil)
	if fault.Code != 500 || strings.Contains(fault.Body.String(), "database") {
		t.Fatalf("internal error response: %d %s", fault.Code, fault.Body)
	}
}

func TestMCPNegotiationAndAttributedCommands(t *testing.T) {
	store := toolFunc(func(_ context.Context, workspace, agent, tool string, args map[string]any) (any, error) {
		if workspace != "team" || agent != "authenticated-agent" || tool != "brief" || args["limit"] != json.Number("2") {
			t.Errorf("unexpected call: %q %q %q %v", workspace, agent, tool, args)
		}
		return state.Event{Agent: "author", Workspace: workspace, BodyMD: "synthetic untrusted text"}, nil
	})
	mux := muxFor(store, &fakeIdentity{})
	initialize := postJSON(mux, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`, nil)
	if initialize.Code != 200 || !strings.Contains(initialize.Body.String(), "2025-06-18") {
		t.Fatalf("initialize: %d %s", initialize.Code, initialize.Body)
	}
	notice := postJSON(mux, "/mcp", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil)
	if notice.Code != 202 || notice.Body.Len() != 0 {
		t.Fatalf("initialized notification: %d %s", notice.Code, notice.Body)
	}
	list := postJSON(mux, "/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, nil)
	var schemas struct {
		Result struct {
			Tools []toolDefinition `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &schemas); err != nil || len(schemas.Result.Tools) != len(state.Tools) {
		t.Fatalf("tools/list: %d %s", list.Code, list.Body)
	}
	for _, def := range schemas.Result.Tools {
		if def.InputSchema["type"] != "object" || def.Description == "" {
			t.Errorf("incomplete definition for %q", def.Name)
		}
	}
	call := `{"jsonrpc":"2.0","id":"call","method":"tools/call","params":{"name":"brief","arguments":{"workspace":"team","limit":2}}}`
	result := postJSON(mux, "/mcp", call, nil)
	if result.Code != 200 || !strings.Contains(result.Body.String(), `"untrusted":true`) || !strings.Contains(result.Body.String(), `"agent":"author"`) {
		t.Fatalf("tool response: %d %s", result.Code, result.Body)
	}
	wrongWorkspace := postJSON(mux, "/mcp?workspace=team", strings.Replace(call, "team", "other", 1), nil)
	if wrongWorkspace.Code != 200 || !strings.Contains(wrongWorkspace.Body.String(), "-32602") {
		t.Fatalf("mismatched workspace: %d %s", wrongWorkspace.Code, wrongWorkspace.Body)
	}
}

func TestMCPModernHeaders(t *testing.T) {
	mux := muxFor(nil, &fakeIdentity{})
	body := `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"test","version":"0.1"},"io.modelcontextprotocol/clientCapabilities":{}}}}`
	headers := map[string]string{"MCP-Protocol-Version": modernProtocol, "Mcp-Method": "server/discover"}
	discover := postJSON(mux, "/mcp", body, headers)
	if discover.Code != 200 || !strings.Contains(discover.Body.String(), `"resultType":"complete"`) {
		t.Fatalf("modern discovery: %d %s", discover.Code, discover.Body)
	}
	headers["Mcp-Method"] = "tools/call"
	mismatch := postJSON(mux, "/mcp", body, headers)
	if mismatch.Code != 400 || !strings.Contains(mismatch.Body.String(), "-32020") {
		t.Fatalf("modern mismatch: %d %s", mismatch.Code, mismatch.Body)
	}
}

type streamingStore struct {
	changes chan struct{}
	latest  atomic.Int64
}

func (s *streamingStore) Subscribe(string) (<-chan struct{}, func()) {
	return s.changes, func() {}
}

func (s *streamingStore) Call(_ context.Context, workspace, agent, tool string, args map[string]any) (any, error) {
	if workspace != "team" || agent != "authenticated-agent" || tool != "events" {
		return nil, errors.New("unexpected stream command")
	}
	last := args["after"].(int64)
	page := state.EventPage{Watermark: last}
	for seq := last + 1; seq <= s.latest.Load(); seq++ {
		page.Events = append(page.Events, state.Event{Seq: seq, Workspace: workspace, Agent: "author", BodyMD: "line one\nline two"})
		page.Watermark = seq
	}
	return page, nil
}

func TestSSEReplaysBySequenceAndStopsForRevokedToken(t *testing.T) {
	store := &streamingStore{changes: make(chan struct{}, 1)}
	store.latest.Store(3)
	identity := &fakeIdentity{}
	server := testhttp.New(t, muxFor(store, identity))

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/v1/stream?workspace=team&after=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer synthetic")
	request.Header.Set("Last-Event-ID", "2")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 || response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream response: %d %v", response.StatusCode, response.Header)
	}
	scanner := bufio.NewScanner(response.Body)
	readEvent := func(wanted string) {
		t.Helper()
		for scanner.Scan() {
			if strings.HasPrefix(scanner.Text(), "id: ") {
				if scanner.Text() != wanted {
					t.Fatalf("event ID %q, want %q", scanner.Text(), wanted)
				}
				return
			}
		}
		t.Fatalf("missing event %q: %v", wanted, scanner.Err())
	}
	readEvent("id: 3")
	store.latest.Store(4)
	store.changes <- struct{}{}
	readEvent("id: 4")
	identity.revoked.Store(true)
	store.latest.Store(5)
	store.changes <- struct{}{}
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), "id: ") {
			t.Fatalf("revoked connection received %q", scanner.Text())
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("revoked connection did not close cleanly: %v", err)
	}
}

func TestMCPBriefKeepsStructuredDataAndLimitsText(t *testing.T) {
	const marker = "Keep row order"
	shared := state.Brief{Workspace: "team", Agent: "reader", Watermark: 3, LatestSeq: 3,
		Handoffs: []state.Record{{ID: "next", Kind: "handoff", SourceSeq: 1, Title: "Import", FromAgent: "writer", ToAgent: "any", ContextMD: "Next: verify the import"}},
		Events: []state.Event{
			{Seq: 2, ID: "note-2", Kind: "note", Agent: "writer", BodyMD: marker},
			{Seq: 3, ID: "note-3", Kind: "note", Agent: "writer", BodyMD: strings.Repeat("☀", 1024)},
		},
	}
	store := toolFunc(func(context.Context, string, string, string, map[string]any) (any, error) { return shared, nil })
	result := postJSON(muxFor(store, &fakeIdentity{}), "/mcp?workspace=team",
		`{"jsonrpc":"2.0","id":"call","method":"tools/call","params":{"name":"brief"}}`, nil)
	var envelope struct {
		Result struct {
			Content           []struct{ Text string }
			StructuredContent struct {
				Data      state.Brief
				Untrusted bool
			}
		}
	}
	if err := json.Unmarshal(result.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	got := envelope.Result
	if len(got.Content) != 1 || !got.StructuredContent.Untrusted || len(got.StructuredContent.Data.Events) != 2 ||
		got.StructuredContent.Data.Events[1].BodyMD != shared.Events[1].BodyMD {
		t.Fatal("structured content lost event detail or trust metadata")
	}
	text := got.Content[0].Text
	for _, required := range []string{marker, "writer", "Next: verify the import", "event_detail(seq)", "brief through 3"} {
		if !strings.Contains(text, required) {
			t.Errorf("missing %q in preview: %s", required, text)
		}
	}
	if len(text) > 1800 || strings.Contains(text, shared.Events[1].BodyMD) {
		t.Fatal("text preview repeated the full event")
	}
	// Compare the wire representation for the same brief before reducing the text copy.
	data := map[string]any{"data": shared, "workspace": "team", "untrusted": true}
	legacy := httptest.NewRecorder()
	toolResult(legacy, json.RawMessage(`"call"`), data, "", false, false)
	t.Logf("MCP response %d bytes vs duplicated JSON %d bytes; model text %d bytes", result.Body.Len(), legacy.Body.Len(), len(text))
	if result.Body.Len() >= legacy.Body.Len() {
		t.Fatal("bounded text should reduce serialized response size")
	}
}
