package transport

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/blairjordan/worktrail/internal/state"
	"github.com/blairjordan/worktrail/internal/testhttp"
	_ "modernc.org/sqlite"
)

func TestNamedRESTEndpointsDispatchThroughState(t *testing.T) {
	var calls []string
	store := toolFunc(func(_ context.Context, workspace, agent, tool string, args map[string]any) (any, error) {
		calls = append(calls, tool)
		if workspace != "team" || agent != "authenticated-agent" {
			t.Errorf("unexpected actor %q on %q", agent, workspace)
		}
		switch tool {
		case "brief":
			if args["limit"] != int64(2) || args["token_budget"] != int64(300) {
				t.Errorf("brief args: %v", args)
			}
			return state.Brief{Workspace: workspace, Agent: agent, Watermark: 7}, nil
		case "events":
			if args["after"] != int64(6) || args["limit"] != int64(1) {
				t.Errorf("events args: %v", args)
			}
			return state.EventPage{Events: []state.Event{{Seq: 7, Agent: agent}}, Watermark: 7}, nil
		case "note":
			if args["body_md"] != "test note" || args["id"] != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
				t.Errorf("append args: %v", args)
			}
			return state.Event{Seq: 8, Agent: agent}, nil
		default:
			t.Errorf("unexpected state command %q", tool)
			return nil, nil
		}
	})
	mux := muxFor(store, &fakeIdentity{})
	for _, test := range []struct {
		path    string
		status  int
		content string
	}{
		{"/v1/brief?workspace=team&limit=2&token_budget=300", http.StatusOK, `"watermark":7`},
		{"/v1/events?workspace=team&after=6&limit=1", http.StatusOK, `"seq":7`},
		{"/v1/events?workspace=team&after=-1", http.StatusBadRequest, "nonnegative integer"},
		{"/v1/brief?workspace=other", http.StatusForbidden, "access is denied"},
	} {
		request := httptest.NewRequest(http.MethodGet, test.path, nil)
		request.Header.Set("Authorization", "Bearer synthetic")
		request.Header.Set("Accept", "application/json, text/event-stream;q=0")
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != test.status || !strings.Contains(response.Body.String(), test.content) {
			t.Fatalf("%s: %d %s", test.path, response.Code, response.Body)
		}
	}
	appendNote := postJSON(mux, "/v1/events", `{"workspace":"team","command":"note","arguments":{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","body_md":"test note"}}`, nil)
	if appendNote.Code != http.StatusOK || !strings.Contains(appendNote.Body.String(), `"seq":8`) {
		t.Fatalf("append: %d %s", appendNote.Code, appendNote.Body)
	}
	readCommand := postJSON(mux, "/v1/events", `{"workspace":"team","command":"brief"}`, nil)
	if readCommand.Code != http.StatusBadRequest || strings.Join(calls, ",") != "brief,events,note" {
		t.Fatalf("read command: %d %s, calls: %v", readCommand.Code, readCommand.Body, calls)
	}
}

func TestMCPResourcesAreScopedAndAttributed(t *testing.T) {
	store := toolFunc(func(_ context.Context, workspace, agent, tool string, args map[string]any) (any, error) {
		if workspace != "team" || agent != "authenticated-agent" {
			t.Errorf("unexpected actor %q on %q", agent, workspace)
		}
		switch tool {
		case "events":
			return state.EventPage{Events: []state.Event{
				{Seq: 1, Kind: "note", SubjectID: "private-note"},
				{Seq: 2, Kind: "decision.accepted", SubjectID: "decision/one"},
			}, Watermark: 2}, nil
		case "brief":
			return state.Brief{Workspace: workspace, Agent: agent, Watermark: 2}, nil
		case "decision":
			if args["decision_id"] != "decision/one" {
				t.Errorf("wrong decision: %v", args)
			}
			return state.Record{ID: "decision/one", Agent: "another-agent", Rationale: "shared text"}, nil
		default:
			t.Errorf("unexpected command %q", tool)
			return nil, nil
		}
	})
	mux := muxFor(store, &fakeIdentity{})
	for _, test := range []struct {
		endpoint string
		body     string
		content  string
		status   int
	}{
		{"/mcp?workspace=team", `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`, "worktrail://workspace/team/decisions/decision%2Fone", 200},
		{"/mcp", `{"jsonrpc":"2.0","id":1,"method":"resources/templates/list"}`, "worktrail://workspace/{workspace}/decisions/{decision_id}", 200},
		{"/mcp", `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"worktrail://workspace/team/brief"}}`, "authenticated-agent", 200},
		{"/mcp?workspace=team", `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"worktrail://workspace/team/decisions/decision%2Fone"}}`, "another-agent", 200},
		{"/mcp?workspace=team", `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"worktrail://workspace/other/brief"}}`, "-32602", 200},
		{"/mcp", `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"worktrail://workspace/other/brief"}}`, "access is denied", 403},
	} {
		response := postJSON(mux, test.endpoint, test.body, nil)
		if response.Code != test.status || !strings.Contains(response.Body.String(), test.content) || strings.Contains(response.Body.String(), "private-note") {
			t.Fatalf("%s %s: %d %s", test.endpoint, test.body, response.Code, response.Body)
		}
		if test.content == "another-agent" {
			var message struct {
				Result struct {
					Contents []struct{ Text string } `json:"contents"`
				} `json:"result"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &message); err != nil || len(message.Result.Contents) != 1 ||
				!strings.Contains(message.Result.Contents[0].Text, `"untrusted":true`) {
				t.Fatalf("missing trust marker: %s", response.Body)
			}
		}
	}
}

func TestMCPResourceNotificationsAreLiveAndStopOnRevocation(t *testing.T) {
	database, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	database.SetMaxOpenConns(1)
	defer database.Close()
	store, err := state.New(database, "sqlite")
	if err != nil {
		t.Fatal(err)
	}
	write := func(tool string, args map[string]any) {
		t.Helper()
		if _, err := store.Call(context.Background(), "team", "another-agent", tool, args); err != nil {
			t.Fatal(err)
		}
	}
	write("decide", map[string]any{"title": "Before connect", "rationale": "existing decision"})
	identity := &fakeIdentity{}
	mux := muxFor(store, identity)
	blocked := httptest.NewRequest(http.MethodGet, "/mcp?workspace=other", nil)
	blocked.Header.Set("Authorization", "Bearer synthetic")
	blocked.Header.Set("Accept", "text/event-stream")
	denial := httptest.NewRecorder()
	mux.ServeHTTP(denial, blocked)
	if denial.Code != http.StatusForbidden {
		t.Fatalf("cross-workspace stream HTTP %d", denial.Code)
	}

	server := testhttp.New(t, mux)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/mcp?workspace=team", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer synthetic")
	request.Header.Set("Accept", "text/event-stream")
	request.Header.Set("MCP-Protocol-Version", protocolVersion)
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("notification stream HTTP %d", response.StatusCode)
	}
	scanner := bufio.NewScanner(response.Body)
	if !scanner.Scan() || scanner.Text() != ": connected" {
		t.Fatalf("notification stream did not connect: %v", scanner.Err())
	}

	write("note", map[string]any{"body_md": "synthetic note"})
	write("decide", map[string]any{"title": "While connected", "rationale": "synthetic decision rationale"})
	found := false
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), "data: ") {
			found = strings.Contains(scanner.Text(), "notifications/resources/list_changed")
			if strings.Contains(scanner.Text(), "synthetic decision rationale") {
				t.Fatal("notification contained workspace event text")
			}
			break
		}
	}
	if !found {
		t.Fatalf("missing notification: %v", scanner.Err())
	}

	identity.revoked.Store(true)
	write("decide", map[string]any{"title": "After revocation", "rationale": "another synthetic rationale"})
	for scanner.Scan() {
		if strings.Contains(scanner.Text(), "notifications/resources/list_changed") {
			t.Fatal("revoked stream emitted a notification")
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("revoked stream did not close cleanly: %v", err)
	}
}
