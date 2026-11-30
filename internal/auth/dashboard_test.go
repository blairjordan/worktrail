package auth

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestDashboardListsAndDisconnectsAgents(t *testing.T) {
	f := newFixture(t)
	tokens, _ := f.approveDevice("laptop-cli")

	home := f.request(http.MethodGet, "/", "", "")
	checkStatus(t, home, http.StatusOK)
	if !strings.Contains(home.Header().Get("Content-Security-Policy"), "style-src 'self'") ||
		!strings.Contains(home.Body.String(), `href="/w/personal"`) || !strings.Contains(home.Body.String(), `href="/w/other"`) {
		t.Fatalf("home did not list both workspaces: %s", home.Body)
	}

	page := f.request(http.MethodGet, "/w/personal", "", "")
	checkStatus(t, page, http.StatusOK)
	for _, want := range []string{"laptop-cli", "Worktrail CLI", "Add agent", "http://localhost:8472/mcp?workspace=personal", "Disconnect agent"} {
		if !strings.Contains(page.Body.String(), want) {
			t.Fatalf("workspace page is missing %q: %s", want, page.Body)
		}
	}
	checkStatus(t, f.request(http.MethodGet, "/w/missing", "", ""), http.StatusNotFound)
	if other := f.request(http.MethodGet, "/w/other", "", ""); strings.Contains(other.Body.String(), "laptop-cli") {
		t.Fatal("an agent approved for personal appeared in another workspace")
	}

	connect := f.request(http.MethodGet, "/w/personal/connect?harness=claude-code", "", "")
	checkStatus(t, connect, http.StatusOK)
	if !strings.Contains(connect.Body.String(), "claude mcp add --transport http --scope user worktrail") {
		t.Fatalf("Claude Code steps missing: %s", connect.Body)
	}
	checkStatus(t, f.request(http.MethodGet, "/w/other/connect", "", ""), http.StatusOK)

	f.member("personal", "viewer-id", "viewer")
	f.server.SetIdentity(fakeIdentity{id: "viewer-id"})
	if viewer := f.request(http.MethodGet, "/w/personal", "", ""); strings.Contains(viewer.Body.String(), "laptop-cli") {
		t.Fatal("a viewer saw another member's agent")
	}
	disconnect := "/w/personal/agents/" + tokens.AgentID + "/disconnect"
	checkStatus(t, f.post(disconnect, url.Values{"csrf": {"test-csrf"}}), http.StatusForbidden)

	f.server.SetIdentity(fakeIdentity{id: "owner-id", owner: true})
	checkStatus(t, f.post(disconnect, url.Values{"csrf": {"wrong"}}), http.StatusForbidden)
	if _, err := f.authenticate(tokens.AccessToken, "personal", "state:read"); err != nil {
		t.Fatalf("rejected requests revoked the agent: %v", err)
	}
	checkStatus(t, f.post(disconnect, url.Values{"csrf": {"test-csrf"}}), http.StatusSeeOther)
	if _, err := f.authenticate(tokens.AccessToken, "personal", "state:read"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("disconnect left the agent signed in: %v", err)
	}
	after := f.request(http.MethodGet, "/w/personal?all=1", "", "")
	if !strings.Contains(after.Body.String(), "Disconnected") || strings.Contains(after.Body.String(), "Disconnect agent") {
		t.Fatalf("disconnected agent still offered a disconnect: %s", after.Body)
	}
}

func TestDashboardCreatesWorkspace(t *testing.T) {
	f := newFixture(t)
	create := url.Values{"csrf": {"test-csrf"}, "workspace": {"team-a"}}
	created := f.post("/workspaces", create)
	checkStatus(t, created, http.StatusSeeOther)
	if created.Header().Get("Location") != "/w/team-a" {
		t.Fatalf("created workspace redirected to %q", created.Header().Get("Location"))
	}
	checkStatus(t, f.request(http.MethodGet, "/w/team-a", "", ""), http.StatusOK)
	checkStatus(t, f.post("/workspaces", create), http.StatusConflict)
	checkStatus(t, f.post("/workspaces", url.Values{"csrf": {"test-csrf"}, "workspace": {"Bad Name"}}), http.StatusBadRequest)

	f.server.SetIdentity(fakeIdentity{id: "member-id"})
	f.member("team-a", "member-id", "member")
	checkStatus(t, f.post("/workspaces", url.Values{"csrf": {"test-csrf"}, "workspace": {"team-b"}}), http.StatusForbidden)
}
