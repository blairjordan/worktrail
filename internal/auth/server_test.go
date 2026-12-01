package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/blairjordan/worktrail/internal/identity"
)

type fakeIdentity struct {
	id    string
	owner bool
}

func (f fakeIdentity) Authenticate(*http.Request) (identity.Principal, bool) {
	return identity.Principal{ID: f.id, Owner: f.owner, CSRF: "test-csrf"}, true
}

func (f fakeIdentity) CheckCSRF(r *http.Request) bool {
	return r.Header.Get("Origin") == "http://localhost:8472" && r.PostForm.Get("csrf") == "test-csrf"
}

type fixture struct {
	t      *testing.T
	db     *sql.DB
	server *Server
	mux    *http.ServeMux
	now    time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	g, err := New(db, "sqlite", "http://localhost:8472")
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, db: db, server: g, mux: http.NewServeMux(), now: time.Unix(1730000000, 0)}
	g.SetIdentity(fakeIdentity{id: "owner-id", owner: true})
	g.now = func() time.Time { return f.now }
	g.Register(f.mux)
	f.member("personal", "owner-id", "owner")
	f.member("other", "owner-id", "member")
	return f
}

func (f *fixture) member(workspace, user, role string) {
	f.t.Helper()
	if err := f.server.AddMember(context.Background(), workspace, user, role); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) request(method, path, body, contentType string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	r.Header.Set("Origin", f.server.issuer)
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	return w
}

func (f *fixture) post(path string, form url.Values) *httptest.ResponseRecorder {
	return f.request(http.MethodPost, path, form.Encode(), "application/x-www-form-urlencoded")
}

func checkStatus(t *testing.T, response *httptest.ResponseRecorder, want int) {
	t.Helper()
	if response.Code != want {
		t.Fatalf("status = %d, want %d, body = %s", response.Code, want, response.Body)
	}
}

func decode[T any](t *testing.T, response *httptest.ResponseRecorder) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

// returnURL reads the client callback from the page served after a consent
// decision. The page must navigate by both meta refresh and link, and must not
// redirect: a 303 from the form POST would be limited by form-action.
func returnURL(t *testing.T, response *httptest.ResponseRecorder) *url.URL {
	t.Helper()
	checkStatus(t, response, http.StatusOK)
	if response.Header().Get("Location") != "" {
		t.Fatal("consent decision redirected instead of rendering a return page")
	}
	body := response.Body.String()
	link := regexp.MustCompile(`id="return" href="([^"]+)"`).FindStringSubmatch(body)
	if len(link) != 2 {
		t.Fatalf("return link missing: %s", body)
	}
	target := html.UnescapeString(link[1])
	refresh := regexp.MustCompile(`http-equiv="refresh" content="0;url=([^"]+)"`).FindStringSubmatch(body)
	if len(refresh) != 2 || html.UnescapeString(refresh[1]) != target {
		t.Fatalf("meta refresh does not match return link: %s", body)
	}
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func checkFailure(t *testing.T, response *httptest.ResponseRecorder, want string) {
	t.Helper()
	checkStatus(t, response, http.StatusBadRequest)
	if got := decode[map[string]string](t, response)["error"]; got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
}

func (f *fixture) client(redirect string) clientMetadata {
	f.t.Helper()
	raw, err := json.Marshal(clientMetadata{
		Name: "Test integration", Redirects: []string{redirect},
		Grants: []string{"authorization_code", "refresh_token"}, AuthMethod: "none",
	})
	if err != nil {
		f.t.Fatal(err)
	}
	response := f.request(http.MethodPost, "/register", string(raw), "application/json")
	checkStatus(f.t, response, http.StatusCreated)
	return decode[clientMetadata](f.t, response)
}

func (f *fixture) authenticate(token, workspace, scope string) (string, error) {
	r := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	return f.server.Authenticate(r, workspace, scope)
}

func TestAuthorizationCodeAndGrantBinding(t *testing.T) {
	f := newFixture(t)
	resource := f.server.resource
	metadata := f.request(http.MethodGet, f.server.ResourceMetadataURL(), "", "")
	checkStatus(t, metadata, http.StatusOK)
	if got := decode[map[string]any](t, metadata)["resource"]; got != resource {
		t.Fatalf("resource metadata = %v, want %v", got, resource)
	}
	redirect := "http://127.0.0.1:8765/callback"
	client := f.client(redirect)
	verifier := strings.Repeat("a", 43)
	query := url.Values{
		"client_id": {client.ID}, "resource": {resource}, "response_type": {"code"},
		"code_challenge": {challengeFor(verifier)}, "code_challenge_method": {"S256"},
		"redirect_uri": {redirect}, "scope": {"state:read state:write"}, "state": {"client-state"},
	}
	query.Set("redirect_uri", "http://127.0.0.1:8766/callback")
	rejected := f.request(http.MethodGet, "/authorize?"+query.Encode(), "", "")
	checkFailure(t, rejected, "invalid_request")
	if rejected.Header().Get("Location") != "" {
		t.Fatal("unregistered redirect was followed")
	}
	query.Set("redirect_uri", redirect)
	query.Set("code_challenge_method", "plain")
	rejected = f.request(http.MethodGet, "/authorize?"+query.Encode(), "", "")
	checkStatus(t, rejected, http.StatusSeeOther)
	if !strings.Contains(rejected.Header().Get("Location"), "error=invalid_request") {
		t.Fatal("plain PKCE did not fail")
	}
	query.Set("code_challenge_method", "S256")
	screen := f.request(http.MethodGet, "/authorize?"+query.Encode(), "", "")
	checkStatus(t, screen, http.StatusOK)
	re := regexp.MustCompile(`name="request" value="([^"]+)"`)
	match := re.FindStringSubmatch(screen.Body.String())
	if len(match) != 2 {
		t.Fatalf("approval request missing: %s", screen.Body)
	}
	approval := url.Values{
		"request": {match[1]}, "csrf": {"wrong"}, "action": {"approve"},
		"agent_name": {"Desktop"}, "scope": {"state:read"}, "workspace": {"personal"},
	}
	checkStatus(t, f.post("/authorize", approval), http.StatusForbidden)
	approval.Set("csrf", "test-csrf")
	approval.Set("workspace", "not-a-member")
	checkStatus(t, f.post("/authorize", approval), http.StatusForbidden)
	approval.Set("workspace", "personal")
	location := returnURL(t, f.post("/authorize", approval))
	if location.Host != "127.0.0.1:8765" || location.Query().Get("state") != "client-state" || location.Query().Get("iss") != f.server.issuer {
		t.Fatalf("invalid callback %s", location)
	}
	code := location.Query().Get("code")
	again := f.post("/authorize", approval)
	checkStatus(t, again, http.StatusBadRequest)
	if !strings.Contains(again.Body.String(), "already been answered") || strings.Contains(again.Body.String(), "code=") {
		t.Fatalf("repeated approval was not explained or leaked a code: %s", again.Body)
	}
	exchange := url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {strings.Repeat("b", 43)},
		"client_id": {client.ID}, "redirect_uri": {redirect}, "resource": {resource},
	}
	checkFailure(t, f.post("/token", exchange), "invalid_grant")
	exchange.Set("code_verifier", verifier)
	exchange.Set("resource", f.server.issuer+"/different")
	checkFailure(t, f.post("/token", exchange), "invalid_target")
	exchange.Set("resource", resource)
	exchange.Set("client_id", "other-client")
	checkFailure(t, f.post("/token", exchange), "invalid_grant")
	exchange.Set("client_id", client.ID)
	response := f.post("/token", exchange)
	checkStatus(t, response, http.StatusOK)
	tokens := decode[tokenResponse](t, response)
	if tokens.ExpiresIn != int64(accessTTL/time.Second) || tokens.Scope != "state:read" || tokens.AgentName != "Desktop" ||
		len(tokens.Workspaces) != 1 || tokens.Workspaces[0] != "personal" || tokens.RefreshToken == "" {
		t.Fatal("incorrect token binding")
	}
	if agent, err := f.authenticate(tokens.AccessToken, "personal", "state:read"); err != nil || agent != tokens.AgentID {
		t.Fatalf("authorization failed: %v", err)
	}
	for _, denied := range [][2]string{{"personal", "state:write"}, {"other", "state:read"}} {
		if _, err := f.authenticate(tokens.AccessToken, denied[0], denied[1]); !errors.Is(err, ErrForbidden) {
			t.Fatalf("unexpected authorization %v: %v", denied, err)
		}
	}
	if _, err := f.authenticate(tokens.RefreshToken, "personal", "state:read"); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("refresh token used as bearer")
	}
	var stored string
	if err := f.db.QueryRow("SELECT hash FROM qw_oauth_tokens WHERE kind='access'").Scan(&stored); err != nil || stored != digest(tokens.AccessToken) {
		t.Fatalf("token was not stored by digest: %v", err)
	}
	checkFailure(t, f.post("/token", exchange), "invalid_grant")
	if _, err := f.authenticate(tokens.AccessToken, "personal", "state:read"); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("authorization code replay did not retire the token family")
	}
}

func (f *fixture) approveDevice(name string) (tokenResponse, url.Values) {
	f.t.Helper()
	return f.approveDeviceIn(name, "personal")
}

func (f *fixture) approveDeviceIn(name string, workspaces ...string) (tokenResponse, url.Values) {
	f.t.Helper()
	request := url.Values{
		"client_id": {cliClient}, "resource": {f.server.resource},
		"scope": {"state:read state:write"}, "workspace": {"personal"}, "agent_name": {name},
	}
	recorded := f.post("/device_authorization", request)
	checkStatus(f.t, recorded, http.StatusOK)
	device := decode[struct {
		Device       string `json:"device_code"`
		User         string `json:"user_code"`
		Verification string `json:"verification_uri_complete"`
		Interval     int    `json:"interval"`
	}](f.t, recorded)
	if device.Interval != pollInterval {
		f.t.Fatal("incorrect polling interval")
	}
	poll := url.Values{
		"grant_type": {deviceGrant}, "device_code": {device.Device},
		"client_id": {cliClient}, "resource": {f.server.resource},
	}
	checkFailure(f.t, f.post("/token", poll), "slow_down")
	f.now = f.now.Add(10 * time.Second)
	checkFailure(f.t, f.post("/token", poll), "authorization_pending")
	checkStatus(f.t, f.request(http.MethodGet, device.Verification, "", ""), http.StatusOK)
	checkStatus(f.t, f.post("/device", url.Values{
		"request": {device.User}, "csrf": {"test-csrf"}, "action": {"approve"},
		"agent_name": {name}, "scope": {"state:read", "state:write"}, "workspace": workspaces,
	}), http.StatusOK)
	f.now = f.now.Add(10 * time.Second)
	issued := f.post("/token", poll)
	checkStatus(f.t, issued, http.StatusOK)
	checkFailure(f.t, f.post("/token", poll), "invalid_grant")
	return decode[tokenResponse](f.t, issued), url.Values{
		"grant_type": {"refresh_token"}, "client_id": {cliClient}, "resource": {f.server.resource},
	}
}

func TestDeviceRefreshReplayAndWorkspaceRole(t *testing.T) {
	f := newFixture(t)
	first, refresh := f.approveDevice("Laptop")
	refresh.Set("refresh_token", first.RefreshToken)
	secondRequest := f.post("/token", refresh)
	checkStatus(t, secondRequest, http.StatusOK)
	second := decode[tokenResponse](t, secondRequest)
	if second.RefreshToken == first.RefreshToken || second.AccessToken == first.AccessToken || second.AgentID != first.AgentID {
		t.Fatal("refresh did not rotate credentials for the original agent")
	}
	checkFailure(t, f.post("/token", refresh), "invalid_grant")
	refresh.Set("refresh_token", second.RefreshToken)
	checkFailure(t, f.post("/token", refresh), "invalid_grant")
	if _, err := f.authenticate(second.AccessToken, "personal", "state:read"); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("rotated access token survived a refresh replay")
	}
	reauthorized, _ := f.approveDevice("Laptop")
	if reauthorized.AgentID != first.AgentID {
		t.Fatal("reauthorization did not preserve the agent identity")
	}
	f.member("personal", "owner-id", "viewer")
	if _, err := f.authenticate(reauthorized.AccessToken, "personal", "state:write"); !errors.Is(err, ErrForbidden) {
		t.Fatal("permission downgrade did not revoke writes")
	}
	if _, err := f.authenticate(reauthorized.AccessToken, "personal", "state:read"); err != nil {
		t.Fatalf("viewer lost read access: %v", err)
	}
	checkStatus(t, f.post("/agents", url.Values{
		"csrf": {"test-csrf"}, "action": {"revoke"}, "agent_id": {reauthorized.AgentID},
	}), http.StatusSeeOther)
	if _, err := f.authenticate(reauthorized.AccessToken, "personal", "state:read"); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("browser agent revocation did not take effect")
	}
}

func TestSigningInAgainReplacesEarlierSignIns(t *testing.T) {
	f := newFixture(t)
	first, refresh := f.approveDevice("Laptop")
	wider, _ := f.approveDeviceIn("Laptop", "personal", "other")
	desktop, _ := f.approveDevice("Desktop")
	page := f.post("/agents", url.Values{
		"csrf": {"test-csrf"}, "action": {"create_token"}, "agent_name": {"Laptop"},
		"workspace": {"personal"}, "scope": {"state:read"},
	})
	checkStatus(t, page, http.StatusOK)
	apiToken := regexp.MustCompile(`id="api-token">(cmn_a_[A-Za-z0-9_-]+)</code>`).FindStringSubmatch(page.Body.String())
	if len(apiToken) != 2 {
		t.Fatal("API token missing")
	}
	if _, err := f.authenticate(first.AccessToken, "personal", "state:read"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("the earlier sign-in survived signing in again: %v", err)
	}
	refresh.Set("refresh_token", first.RefreshToken)
	checkFailure(t, f.post("/token", refresh), "invalid_grant")

	// A sign-in for personal alone must not retire one that also covers other.
	latest, _ := f.approveDevice("Laptop")
	for name, token := range map[string]string{
		"wider sign-in": wider.AccessToken, "latest sign-in": latest.AccessToken,
		"other agent": desktop.AccessToken, "API token": apiToken[1],
	} {
		if _, err := f.authenticate(token, "personal", "state:read"); err != nil {
			t.Errorf("%s stopped working: %v", name, err)
		}
	}
	if latest.AgentID != first.AgentID || desktop.AgentID == first.AgentID {
		t.Fatal("agent identities changed")
	}
}

func TestConcurrentRefreshRetiresFamily(t *testing.T) {
	f := newFixture(t)
	creds, fields := f.approveDevice("Runner")
	fields.Set("refresh_token", creds.RefreshToken)
	var calls sync.WaitGroup
	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		calls.Go(func() { responses <- f.post("/token", fields) })
	}
	calls.Wait()
	close(responses)
	var success, conflict int
	for response := range responses {
		switch response.Code {
		case http.StatusOK:
			success++
			next := decode[tokenResponse](t, response)
			if _, err := f.authenticate(next.AccessToken, "personal", "state:read"); !errors.Is(err, ErrUnauthorized) {
				t.Fatal("credentials survived concurrent refresh replay")
			}
		case http.StatusBadRequest:
			checkFailure(t, response, "invalid_grant")
			conflict++
		default:
			t.Fatalf("refresh failed with %d: %s", response.Code, response.Body)
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatalf("refresh successes = %d, conflicts = %d", success, conflict)
	}
}

func TestWorkspaceCreationAndInvitationAuthorization(t *testing.T) {
	f := newFixture(t)
	newWorkspace := url.Values{"csrf": {"test-csrf"}, "action": {"workspace"}, "workspace": {"team"}}
	checkStatus(t, f.post("/agents", newWorkspace), http.StatusSeeOther)
	checkStatus(t, f.post("/agents", newWorkspace), http.StatusConflict)
	if err := f.server.CanInvite(context.Background(), "owner-id", "team"); err != nil {
		t.Fatal(err)
	}
	for _, workspace := range []string{"personal", "other", "nonexistent"} {
		if err := f.server.CanInvite(context.Background(), "owner-id", workspace); !errors.Is(err, ErrForbidden) {
			t.Fatalf("unexpected invite permission for %s: %v", workspace, err)
		}
	}
	f.server.SetIdentity(fakeIdentity{id: "member-id"})
	newWorkspace.Set("workspace", "new-team")
	checkStatus(t, f.post("/agents", newWorkspace), http.StatusForbidden)
}

func TestClientDocumentAddressPolicyAndRedirects(t *testing.T) {
	for _, raw := range []string{"127.0.0.1", "169.254.169.254", "10.0.0.1", "100.64.0.1", "192.0.2.1", "::ffff:127.0.0.1", "fc00::1", "64:ff9b::a00:1", "2001:db8::1"} {
		if publicIP(netip.MustParseAddr(raw)) {
			t.Errorf("nonpublic address accepted: %s", raw)
		}
	}
	for _, raw := range []string{"8.8.8.8", "2606:4700:4700::1111"} {
		if !publicIP(netip.MustParseAddr(raw)) {
			t.Errorf("public address blocked: %s", raw)
		}
	}
	for _, redirect := range []string{"http://localhost:8912/cb", "http://127.0.0.1:8912/cb", "http://[::1]:8912/cb"} {
		if !validRedirect(redirect, true) {
			t.Errorf("loopback redirect blocked: %s", redirect)
		}
	}
	for _, redirect := range []string{"http://example.com/cb", "http://localhost.example.com/cb", "https://example.com/cb",
		"http://localhost:8912/cb#fragment", "http://user@localhost:8912/cb", "http://localhost:999999/cb"} {
		if validRedirect(redirect, true) {
			t.Errorf("unsafe native redirect accepted: %s", redirect)
		}
	}
}

func TestCreateScopedAPIToken(t *testing.T) {
	f := newFixture(t)
	f.member("other", "viewer-id", "viewer")
	f.server.SetIdentity(fakeIdentity{id: "viewer-id"})

	page := f.request(http.MethodGet, "/agents", "", "")
	checkStatus(t, page, http.StatusOK)
	if !strings.Contains(page.Body.String(), "Create an API token") ||
		strings.Contains(page.Body.String(), `name="scope" value="state:write"`) {
		t.Fatal("viewer did not get a read-only token form")
	}
	fields := url.Values{
		"csrf": {"wrong"}, "action": {"create_token"}, "agent_name": {"CI reader"},
		"workspace": {"other"}, "scope": {"state:read"},
	}
	checkStatus(t, f.post("/agents", fields), http.StatusForbidden)
	fields.Set("csrf", "test-csrf")
	fields.Set("workspace", "personal")
	checkStatus(t, f.post("/agents", fields), http.StatusForbidden)
	fields.Set("workspace", "other")
	fields.Set("scope", "state:write")
	checkStatus(t, f.post("/agents", fields), http.StatusForbidden)
	fields.Set("scope", "admin")
	checkStatus(t, f.post("/agents", fields), http.StatusBadRequest)
	fields.Set("scope", "state:read")
	fields.Add("workspace", "personal")
	checkStatus(t, f.post("/agents", fields), http.StatusBadRequest)
	fields.Set("workspace", "other")

	create := func() string {
		t.Helper()
		result := f.post("/agents", fields)
		checkStatus(t, result, http.StatusOK)
		if result.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("secret response may be cached")
		}
		token := regexp.MustCompile(`id="api-token">(cmn_a_[A-Za-z0-9_-]+)</code>`).
			FindStringSubmatch(result.Body.String())
		if len(token) != 2 {
			t.Fatal("new secret did not appear in the token response")
		}
		return token[1]
	}
	token := create()
	agent, err := f.authenticate(token, "other", "state:read")
	if err != nil {
		t.Fatalf("could not use API token: %v", err)
	}
	if _, err := f.authenticate(token, "personal", "state:read"); !errors.Is(err, ErrForbidden) {
		t.Fatal("API token gained access to another workspace")
	}
	if _, err := f.authenticate(token, "other", "state:write"); !errors.Is(err, ErrForbidden) {
		t.Fatal("viewer API token gained write access")
	}
	var tokenExpiry, familyExpiry int64
	var refreshed int
	err = f.db.QueryRow(`SELECT t.expires,f.expires,f.refresh_allowed FROM qw_oauth_tokens t
		JOIN qw_oauth_families f ON f.id=t.family WHERE t.hash=? AND t.kind='access'`, digest(token)).
		Scan(&tokenExpiry, &familyExpiry, &refreshed)
	wantExpiry := f.now.Add(apiTokenTTL).Unix()
	if err != nil || tokenExpiry != wantExpiry || familyExpiry != wantExpiry || refreshed != 0 {
		t.Fatalf("invalid persisted credential lifetime: %v", err)
	}
	page = f.request(http.MethodGet, "/agents", "", "")
	checkStatus(t, page, http.StatusOK)
	if strings.Contains(page.Body.String(), token) {
		t.Fatal("management page displayed the original secret again")
	}
	checkStatus(t, f.post("/agents", url.Values{
		"csrf": {"test-csrf"}, "action": {"revoke"}, "agent_id": {agent},
	}), http.StatusSeeOther)
	if _, err := f.authenticate(token, "other", "state:read"); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("agent revocation did not revoke the API token")
	}
	next := create()
	if next == token {
		t.Fatal("repeated creation did not issue a unique token")
	}
	f.now = f.now.Add(apiTokenTTL)
	if _, err := f.authenticate(next, "other", "state:read"); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("API token remained usable at its deadline")
	}
}

func TestWorkspaceReadersSeeAgentNames(t *testing.T) {
	f := newFixture(t)
	laptop, _ := f.approveDevice("Laptop")
	token := func(name, workspace, scope string) string {
		t.Helper()
		page := f.post("/agents", url.Values{
			"csrf": {"test-csrf"}, "action": {"create_token"}, "agent_name": {name},
			"workspace": {workspace}, "scope": {scope},
		})
		checkStatus(t, page, http.StatusOK)
		found := regexp.MustCompile(`id="api-token">(cmn_a_[A-Za-z0-9_-]+)</code>`).FindStringSubmatch(page.Body.String())
		if len(found) != 2 {
			t.Fatal("API token missing")
		}
		return found[1]
	}
	reader := token("Reader", "personal", "state:read")
	courier := token("Courier", "personal", "handoff:receive")
	token("Elsewhere", "other", "state:read")
	list := func(bearer, workspace string) ([]Agent, error) {
		r := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
		r.Header.Set("Authorization", "Bearer "+bearer)
		r.RemoteAddr = "192.0.2.7:4000"
		return f.server.ListAgents(r, workspace)
	}
	// Record a connection for each agent, so there is something to withhold.
	f.now = f.now.Add(2 * time.Minute)
	for _, bearer := range []string{laptop.AccessToken, reader, courier} {
		if _, err := list(bearer, "personal"); err != nil {
			t.Fatal(err)
		}
	}

	agents, err := list(reader, "personal")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]Agent{}
	for _, agent := range agents {
		names[agent.Name] = agent
	}
	if len(agents) != 3 || names["Laptop"].ID != laptop.AgentID || !names["Laptop"].Active {
		t.Fatalf("a reader did not see the workspace's agents: %+v", agents)
	}
	if names["Laptop"].LastUsed != nil || names["Laptop"].LastIP != "" || names["Courier"].LastIP != "" {
		t.Fatal("a reader saw when or from where another agent connected")
	}
	if names["Reader"].LastUsed == nil || names["Reader"].LastIP != "192.0.2.7" {
		t.Fatal("a reader lost its own connection details")
	}

	agents, err = list(courier, "personal")
	if err != nil || len(agents) != 1 || agents[0].Name != "Courier" {
		t.Fatalf("an agent without read access saw other agents: %+v, %v", agents, err)
	}
	if _, err := list(reader, "other"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a reader listed a workspace it was not granted: %v", err)
	}
}

func TestNativeLoopbackAuthorizationBindsTheEphemeralRedirect(t *testing.T) {
	f := newFixture(t)
	const registered = "http://127.0.0.1:8765/callback?mode=oauth"
	const callback = "http://127.0.0.1:8766/callback?mode=oauth"
	body, err := json.Marshal(clientMetadata{
		Name: "Native application", Redirects: []string{registered}, Application: "native",
	})
	if err != nil {
		t.Fatal(err)
	}
	registration := f.request(http.MethodPost, "/register", string(body), "application/json")
	checkStatus(t, registration, http.StatusCreated)
	client := decode[clientMetadata](t, registration)
	verifier := strings.Repeat("z", 43)
	query := url.Values{
		"client_id": {client.ID}, "resource": {f.server.resource}, "response_type": {"code"},
		"code_challenge": {challengeFor(verifier)}, "code_challenge_method": {"S256"},
		"redirect_uri": {callback}, "scope": {"state:read"},
	}
	for _, outsideRegistration := range []string{
		"https://127.0.0.1:8766/callback?mode=oauth", "http://127.0.0.2:8766/callback?mode=oauth",
		"http://localhost:8766/callback?mode=oauth", "http://127.0.0.1:8766/other?mode=oauth",
		"http://127.0.0.1:8766/callback?mode=another", "http://127.0.0.1:8766/%63allback?mode=oauth",
	} {
		query.Set("redirect_uri", outsideRegistration)
		response := f.request(http.MethodGet, "/authorize?"+query.Encode(), "", "")
		checkFailure(t, response, "invalid_request")
		if response.Header().Get("Location") != "" {
			t.Fatal("disallowed callback was followed")
		}
	}
	query.Set("redirect_uri", callback)
	consent := f.request(http.MethodGet, "/authorize?"+query.Encode(), "", "")
	checkStatus(t, consent, http.StatusOK)
	match := regexp.MustCompile(`name="request" value="([^"]+)"`).FindStringSubmatch(consent.Body.String())
	if len(match) != 2 {
		t.Fatal("missing consent request")
	}
	location := returnURL(t, f.post("/authorize", url.Values{
		"request": {match[1]}, "csrf": {"test-csrf"}, "action": {"approve"},
		"agent_name": {"Native"}, "scope": {"state:read"}, "workspace": {"personal"},
	}))
	if location.Host != "127.0.0.1:8766" || location.Path != "/callback" || location.Query().Get("mode") != "oauth" {
		t.Fatal("callback did not preserve the authorized dynamic URI")
	}
	exchange := url.Values{
		"grant_type": {"authorization_code"}, "code": {location.Query().Get("code")}, "code_verifier": {verifier},
		"client_id": {client.ID}, "redirect_uri": {registered}, "resource": {f.server.resource},
	}
	checkFailure(t, f.post("/token", exchange), "invalid_grant")
	exchange.Set("redirect_uri", callback)
	checkStatus(t, f.post("/token", exchange), http.StatusOK)
}

func TestNativeLoopbackRedirectMatching(t *testing.T) {
	for _, tc := range []struct {
		application, registered, requested string
		want                               bool
	}{
		{"native", "http://[::1]/cb", "http://[::1]:8200/cb", true},
		{"native", "http://127.0.0.1/cb", "http://127.0.0.1:8200/cb", true},
		{"native", "http://localhost/cb", "http://localhost:8200/cb", true},
		{"native", "http://localhost/cb", "http://127.0.0.1:8200/cb", false},
		{"native", "http://127.0.0.1/cb", "http://localhost:8200/cb", false},
		{"native", "http://localhost/cb", "http://localhost.example:8200/cb", false},
		{"native", "http://[0:0:0:0:0:0:0:1]/cb", "http://[::1]:8200/cb", false},
		{"native", "https://127.0.0.1/cb", "https://127.0.0.1:8200/cb", false},
		{"native", "http://127.0.0.1/cb", "http://127.0.0.1:0/cb", false},
		{"web", "http://127.0.0.1/cb", "http://127.0.0.1:8200/cb", false},
		{"web", "http://localhost/cb", "http://localhost:8200/cb", false},
		// A client that states no type and lists only loopback callbacks can
		// only be a local application, as with Claude Code's metadata document.
		{"", "http://127.0.0.1/cb", "http://127.0.0.1:8200/cb", true},
		{"", "http://localhost/callback", "http://localhost:48621/callback", true},
		{"", "http://127.0.0.1:8765/cb", "http://127.0.0.1:8200/cb", false},
	} {
		c := clientMetadata{Application: tc.application, Redirects: []string{tc.registered}}
		if got := c.matchesRedirect(tc.requested); got != tc.want {
			t.Errorf("%q callback %q to %q accepted = %v, want %v", tc.application, tc.registered, tc.requested, got, tc.want)
		}
	}
	mixed := clientMetadata{Redirects: []string{"http://localhost/cb", "https://app.example/cb"}}
	if mixed.matchesRedirect("http://localhost:8200/cb") {
		t.Error("a client with a web callback varied its loopback port without declaring itself native")
	}
}

func TestCanonicalPublicOriginAndResource(t *testing.T) {
	for input, want := range map[string]string{
		"HTTPS://Worktrail.Example:443/": "https://worktrail.example",
		"http://LOCALHOST:80":            "http://localhost",
		"https://Worktrail.Example:8443": "https://worktrail.example:8443",
	} {
		origin, err := PublicOrigin(input)
		if err != nil || origin.String() != want {
			t.Errorf("origin of %q = %v, %v, want %q", input, origin, err, want)
		}
	}
	for _, input := range []string{
		"", "https:worktrail.example", "https://user@worktrail.example", "https://worktrail.example?",
		"https://worktrail.example#", "https://worktrail.example/mcp", "https://worktrail.example/%2f",
		"https://worktrail.example:65536", "https://worktrail.example:", "https://[worktrail.example]",
		"http://worktrail.example", "https://worktrail.example.",
	} {
		if _, err := PublicOrigin(input); err == nil {
			t.Errorf("unexpectedly accepted public origin %q", input)
		}
	}
	s := Server{issuer: "https://worktrail.example"}
	for _, input := range []string{"https://worktrail.example/mcp", "HTTPS://Worktrail.Example:443/mcp"} {
		if !s.matchesResource(input) {
			t.Errorf("unexpectedly rejected equivalent audience %q", input)
		}
	}
	for _, input := range []string{
		"https://another.example/mcp", "http://worktrail.example/mcp",
		"https://worktrail.example:8443/mcp", "https://worktrail.example/mcp/",
		"https://worktrail.example/%6dcp", "https://worktrail.example/mcp?", "https://worktrail.example/mcp#",
	} {
		if s.matchesResource(input) {
			t.Errorf("unexpectedly accepted different audience %q", input)
		}
	}
}
