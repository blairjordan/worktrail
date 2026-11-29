package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"html"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/blairjordan/worktrail/internal/auth"
	"github.com/blairjordan/worktrail/internal/state"
	"github.com/fxamacker/cbor/v2"
)

const (
	testOrigin = "http://localhost:8472"
	testRP     = "localhost"
	resource   = testOrigin + "/mcp"
	callback   = "http://127.0.0.1:43521/callback"
)

type flowClient struct {
	t       *testing.T
	handler http.Handler
	jar     http.CookieJar
}

func (c flowClient) request(method, path, media string, body []byte, headers map[string]string, expected int) *httptest.ResponseRecorder {
	c.t.Helper()
	request := httptest.NewRequest(method, testOrigin+path, bytes.NewReader(body))
	request.Header.Set("Content-Type", media)
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	if c.jar != nil {
		for _, cookie := range c.jar.Cookies(request.URL) {
			request.AddCookie(cookie)
		}
	}
	response := httptest.NewRecorder()
	c.handler.ServeHTTP(response, request)
	if c.jar != nil {
		c.jar.SetCookies(request.URL, response.Result().Cookies())
	}
	if response.Code != expected {
		c.t.Fatalf("%s %s: status %d, want %d, body %s", method, request.URL.Path, response.Code, expected, response.Body)
	}
	return response
}

func (c flowClient) json(path string, body any, headers map[string]string, expected int) *httptest.ResponseRecorder {
	c.t.Helper()
	return c.request(http.MethodPost, path, "application/json", jsonBytes(c.t, body), headers, expected)
}

func (c flowClient) form(path string, body url.Values, headers map[string]string, expected int) *httptest.ResponseRecorder {
	c.t.Helper()
	return c.request(http.MethodPost, path, "application/x-www-form-urlencoded", []byte(body.Encode()), headers, expected)
}

func jsonBytes(t *testing.T, body any) []byte {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func decode[T any](t *testing.T, response *httptest.ResponseRecorder) T {
	t.Helper()
	var target T
	if err := json.Unmarshal(response.Body.Bytes(), &target); err != nil {
		t.Fatal(err)
	}
	return target
}

func hiddenValue(t *testing.T, body *httptest.ResponseRecorder, name string) string {
	t.Helper()
	pattern := regexp.MustCompile(`name="` + regexp.QuoteMeta(name) + `" value="([^"]+)"`)
	match := pattern.FindStringSubmatch(body.Body.String())
	if len(match) != 2 {
		t.Fatalf("missing hidden %s field", name)
	}
	return match[1]
}

type passkeyOptions struct {
	PublicKey struct {
		Challenge string `json:"challenge"`
		User      struct {
			ID string `json:"id"`
		} `json:"user"`
	} `json:"publicKey"`
}

// virtualPasskey signs the server's actual challenges with a local ES256 key.
type virtualPasskey struct {
	private *ecdsa.PrivateKey
	id      []byte
	userID  string
}

func (p virtualPasskey) credential(t *testing.T, challenge, ceremony string) (map[string]any, []byte) {
	t.Helper()
	clientData := jsonBytes(t, map[string]any{
		"type": ceremony, "challenge": challenge, "origin": testOrigin, "crossOrigin": false,
	})
	id := base64.RawURLEncoding.EncodeToString(p.id)
	return map[string]any{
		"type": "public-key", "id": id, "rawId": id,
		"clientExtensionResults": map[string]any{},
	}, clientData
}

func (p virtualPasskey) registration(t *testing.T, challenge string) map[string]any {
	t.Helper()
	credential, clientData := p.credential(t, challenge, "webauthn.create")
	x, y := p.private.X.FillBytes(make([]byte, 32)), p.private.Y.FillBytes(make([]byte, 32))
	// COSE encodes the public part of an ES256 credential as an EC2 key on P-256.
	cose, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: x, -3: y})
	if err != nil {
		t.Fatal(err)
	}
	rpIDHash := sha256.Sum256([]byte(testRP))
	// Authenticator data carries UP, UV and AT, a zero counter, an AAGUID, and the credential.
	authenticatorData := append(rpIDHash[:], 0x45, 0, 0, 0, 0)
	authenticatorData = append(authenticatorData, make([]byte, 16)...)
	authenticatorData = binary.BigEndian.AppendUint16(authenticatorData, uint16(len(p.id)))
	authenticatorData = append(authenticatorData, p.id...)
	authenticatorData = append(authenticatorData, cose...)
	attestationObject, err := cbor.Marshal(map[string]any{
		"fmt": "none", "authData": authenticatorData, "attStmt": map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	credential["response"] = map[string]string{
		"clientDataJSON":    base64.RawURLEncoding.EncodeToString(clientData),
		"attestationObject": base64.RawURLEncoding.EncodeToString(attestationObject),
	}
	return credential
}

func (p virtualPasskey) assertion(t *testing.T, challenge string) map[string]any {
	t.Helper()
	credential, clientData := p.credential(t, challenge, "webauthn.get")
	rpIDHash := sha256.Sum256([]byte(testRP))
	// The first assertion has UP, UV and a monotonically increasing counter.
	authenticatorData := append(rpIDHash[:], 0x05, 0, 0, 0, 1)
	clientDataHash := sha256.Sum256(clientData)
	verificationDigest := sha256.Sum256(append(bytes.Clone(authenticatorData), clientDataHash[:]...))
	signature, err := ecdsa.SignASN1(rand.Reader, p.private, verificationDigest[:])
	if err != nil {
		t.Fatal(err)
	}
	credential["response"] = map[string]string{
		"clientDataJSON":    base64.RawURLEncoding.EncodeToString(clientData),
		"authenticatorData": base64.RawURLEncoding.EncodeToString(authenticatorData),
		"signature":         base64.RawURLEncoding.EncodeToString(signature),
		"userHandle":        p.userID,
	}
	return credential
}

type oauthToken struct {
	Access string `json:"access_token"`
}

func TestPasskeyOAuthAndSharedWorkspace(t *testing.T) {
	ctx := t.Context()
	db, dialect, err := openDatabase(ctx, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	origin, err := url.Parse(testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	handler, people, err := newServerHandler(ctx, db, dialect, origin)
	if err != nil {
		t.Fatal(err)
	}
	link, err := people.PrepareSetup(ctx)
	if err != nil {
		t.Fatal(err)
	}
	setup, err := url.Parse(link)
	if err != nil || setup.Fragment == "" {
		t.Fatal("owner setup link missing")
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := flowClient{t: t, handler: handler, jar: jar}
	machine := flowClient{t: t, handler: handler}
	sameOrigin := map[string]string{"Origin": testOrigin}
	registration := decode[passkeyOptions](t, browser.json("/identity/setup/begin",
		map[string]string{"token": setup.Fragment}, sameOrigin, http.StatusOK))
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	passkey := virtualPasskey{private: private, id: []byte("synthetic test authenticator"), userID: registration.PublicKey.User.ID}
	browser.json("/identity/setup/finish", passkey.registration(t, registration.PublicKey.Challenge), sameOrigin, http.StatusOK)
	if reopened, err := people.PrepareSetup(ctx); err != nil || reopened != "" {
		t.Fatal("owner setup reopened after enrollment")
	}
	account := browser.request(http.MethodGet, "/account", "", nil, nil, http.StatusOK)
	browser.form("/logout", url.Values{"csrf": {hiddenValue(t, account, "csrf")}}, sameOrigin, http.StatusSeeOther)

	registered := decode[struct {
		ID string `json:"client_id"`
	}](t, machine.json("/register", map[string]any{
		"client_name": "Integration test", "redirect_uris": []string{callback},
		"token_endpoint_auth_method": "none", "application_type": "native",
	}, nil, http.StatusCreated))
	if registered.ID == "" {
		t.Fatal("client registration missing ID")
	}

	authorizationURL := func(verifier, nonce string) string {
		challenge := sha256.Sum256([]byte(verifier))
		return "/authorize?" + (url.Values{
			"response_type": {"code"}, "client_id": {registered.ID}, "redirect_uri": {callback}, "resource": {resource},
			"scope": {"state:read state:write"}, "state": {nonce}, "code_challenge_method": {"S256"},
			"code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])},
		}).Encode()
	}
	approve := func(path, name, verifier, expectedState string, scopes ...string) oauthToken {
		t.Helper()
		consent := browser.request(http.MethodGet, path, "", nil, nil, http.StatusOK)
		if !strings.Contains(consent.Body.String(), `name="workspace" value="personal"`) {
			t.Fatal("owner's personal workspace was not shown on consent form")
		}
		reply := browser.form("/authorize", url.Values{
			"request": {hiddenValue(t, consent, "request")}, "csrf": {hiddenValue(t, consent, "csrf")},
			"agent_name": {name}, "action": {"approve"}, "workspace": {"personal"}, "scope": scopes,
		}, sameOrigin, http.StatusOK)
		link := regexp.MustCompile(`id="return" href="([^"]+)"`).FindStringSubmatch(reply.Body.String())
		if len(link) != 2 {
			t.Fatal("consent approval did not render a return link")
		}
		result, err := url.Parse(html.UnescapeString(link[1]))
		if err != nil || result.Scheme+"://"+result.Host+result.Path != callback {
			t.Fatal("invalid OAuth callback")
		}
		fields := result.Query()
		if fields.Get("state") != expectedState || fields.Get("iss") != testOrigin || fields.Get("code") == "" {
			t.Fatal("missing callback state, issuer, or authorization code")
		}
		token := decode[oauthToken](t, machine.form("/token", url.Values{
			"grant_type": {"authorization_code"}, "code": {fields.Get("code")}, "redirect_uri": {callback},
			"client_id": {registered.ID}, "resource": {resource}, "code_verifier": {verifier},
		}, nil, http.StatusOK))
		if !strings.HasPrefix(token.Access, "cmn_a_") {
			t.Fatal("missing bearer grant")
		}
		return token
	}

	writerVerifier := strings.Repeat("a", 43)
	writerAuth := authorizationURL(writerVerifier, "writer-state")
	gate := browser.request(http.MethodGet, writerAuth, "", nil, nil, http.StatusSeeOther)
	login, err := url.Parse(gate.Header().Get("Location"))
	if err != nil || login.Path != "/login" || login.Query().Get("return_to") != writerAuth {
		t.Fatal("authorization did not preserve its sign-in return path")
	}
	assertion := decode[passkeyOptions](t, browser.json("/identity/login/begin",
		map[string]string{"return_to": login.Query().Get("return_to")}, sameOrigin, http.StatusOK))
	destination := decode[struct {
		Redirect string `json:"redirect"`
	}](t, browser.json("/identity/login/finish", passkey.assertion(t, assertion.PublicKey.Challenge), sameOrigin, http.StatusOK))
	if destination.Redirect != writerAuth {
		t.Fatal("passkey login did not return to OAuth consent")
	}
	writer := approve(writerAuth, "writer", writerVerifier, "writer-state", "state:read", "state:write")
	readerVerifier := strings.Repeat("b", 43)
	reader := approve(authorizationURL(readerVerifier, "reader-state"), "reader", readerVerifier, "reader-state", "state:read")

	callREST := func(token oauthToken, workspace, name string, args map[string]any, status int) *httptest.ResponseRecorder {
		t.Helper()
		return machine.json("/v1/tools/"+name, map[string]any{"workspace": workspace, "arguments": args},
			map[string]string{"Authorization": "Bearer " + token.Access}, status)
	}
	callMCP := func(token oauthToken, name string, args map[string]any, status int) *httptest.ResponseRecorder {
		t.Helper()
		return machine.json("/mcp?workspace=personal", map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": name, "arguments": args},
		}, map[string]string{
			"Authorization": "Bearer " + token.Access, "MCP-Protocol-Version": "2025-11-25",
			"Accept": "application/json, text/event-stream",
		}, status)
	}

	machine.json("/mcp?workspace=personal", map[string]any{}, nil, http.StatusUnauthorized)
	const sharedNote = "Preserve the source row order."
	note := decode[state.Event](t, callREST(writer, "personal", "note",
		map[string]any{"body_md": sharedNote}, http.StatusOK))
	for _, response := range []*httptest.ResponseRecorder{
		callREST(reader, "personal", "note", map[string]any{"body_md": "No write permission."}, http.StatusForbidden),
		callMCP(reader, "note", map[string]any{"body_md": "No write permission."}, http.StatusForbidden),
	} {
		got := response.Header().Get("WWW-Authenticate")
		want := `Bearer error="insufficient_scope", scope="state:write", resource_metadata="` + testOrigin +
			`/.well-known/oauth-protected-resource/mcp"`
		if got != want {
			t.Fatalf("scope step-up challenge = %q, want %q", got, want)
		}
	}
	privateWorkspace := callREST(reader, "another", "brief", map[string]any{}, http.StatusForbidden)
	if got := privateWorkspace.Header().Get("WWW-Authenticate"); got != "" {
		t.Fatalf("workspace denial sent an inappropriate scope challenge: %q", got)
	}
	brief := decode[struct {
		Result struct {
			Structured struct {
				Data      state.Brief `json:"data"`
				Workspace string      `json:"workspace"`
				Untrusted bool        `json:"untrusted"`
			} `json:"structuredContent"`
		} `json:"result"`
	}](t, callMCP(reader, "brief", map[string]any{}, http.StatusOK)).Result.Structured
	if !brief.Untrusted || brief.Workspace != "personal" || len(brief.Data.Events) != 1 ||
		brief.Data.Events[0].ID != note.ID || brief.Data.Events[0].BodyMD != sharedNote ||
		brief.Data.Events[0].Agent != note.Agent || brief.Data.Agent == note.Agent ||
		brief.Data.Watermark != note.Seq {
		t.Fatalf("MCP brief did not return the attributed REST write: %+v", brief)
	}
	ack := callMCP(reader, "ack", map[string]any{"seq": brief.Data.Watermark}, http.StatusOK)
	if !strings.Contains(ack.Body.String(), `"structuredContent"`) || strings.Contains(ack.Body.String(), `"isError":true`) {
		t.Fatalf("MCP acknowledge failed: %s", ack.Body)
	}
	readerAfterAck := decode[state.Brief](t, callREST(reader, "personal", "brief", map[string]any{}, http.StatusOK))
	writerAfterAck := decode[state.Brief](t, callREST(writer, "personal", "brief", map[string]any{}, http.StatusOK))
	if len(readerAfterAck.Events) != 0 || readerAfterAck.LastAckSeq != note.Seq ||
		len(writerAfterAck.Events) != 1 || writerAfterAck.Events[0].ID != note.ID {
		t.Fatal("acknowledging from MCP did not advance only the reader's REST cursor")
	}

	agents := browser.request(http.MethodGet, "/agents", "", nil, nil, http.StatusOK)
	browser.form("/agents", url.Values{
		"csrf": {hiddenValue(t, agents, "csrf")}, "agent_id": {brief.Data.Agent}, "action": {"revoke"},
	}, sameOrigin, http.StatusSeeOther)
	callMCP(reader, "brief", map[string]any{}, http.StatusUnauthorized)
	callREST(reader, "personal", "brief", map[string]any{}, http.StatusUnauthorized)
	callREST(writer, "personal", "brief", map[string]any{}, http.StatusOK)
}

func TestHTTPSPublicOriginBehindHTTPProxy(t *testing.T) {
	ctx := t.Context()
	db, dialect, err := openDatabase(ctx, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	origin, err := auth.PublicOrigin("HTTPS://Worktrail.Example:443/")
	if err != nil {
		t.Fatal(err)
	}
	handler, people, err := newServerHandler(ctx, db, dialect, origin)
	if err != nil {
		t.Fatal(err)
	}
	const public = "https://worktrail.example"

	request := func(method, path, host, peer, browserOrigin, media string, body []byte, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://backend:8472"+path, bytes.NewReader(body))
		r.Host, r.RemoteAddr = host, peer
		r.Header.Set("Forwarded", "for=192.0.2.1;proto=http;host=incorrect.example")
		r.Header.Set("X-Forwarded-Host", "worktrail.example")
		r.Header.Set("X-Forwarded-Proto", "http")
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		if browserOrigin != "" {
			r.Header.Set("Origin", browserOrigin)
		}
		if media != "" {
			r.Header.Set("Content-Type", media)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s at %s: status = %d, want %d", method, path, host, w.Code, want)
		}
		return w
	}

	metadataURL := "/.well-known/oauth-protected-resource/mcp"
	meta := request(http.MethodGet, metadataURL, "worktrail.example", "127.0.0.1:1000", "", "", nil, http.StatusOK)
	if got := decode[map[string]any](t, meta)["resource"]; got != public+"/mcp" {
		t.Fatalf("reverse proxy discovery resource = %q", got)
	}
	request(http.MethodGet, metadataURL, "WORKTRAIL.EXAMPLE:443", "127.0.0.1:1000", "", "", nil, http.StatusOK)
	request(http.MethodGet, metadataURL, "backend:8472", "127.0.0.1:1000", "", "", nil, http.StatusBadRequest)
	request(http.MethodGet, metadataURL, "worktrail.example:8443", "127.0.0.1:1000", "", "", nil, http.StatusBadRequest)
	request(http.MethodGet, "/healthz", "localhost:8472", "[::1]:1000", "", "", nil, http.StatusOK)
	request(http.MethodHead, "/healthz", "127.0.0.1:8472", "127.0.0.1:1000", "", "", nil, http.StatusOK)
	request(http.MethodGet, "/healthz", "localhost:8472", "192.0.2.50:1000", "", "", nil, http.StatusBadRequest)
	request(http.MethodPost, "/healthz", "localhost:8472", "127.0.0.1:1000", "", "", nil, http.StatusBadRequest)

	setup, err := people.PrepareSetup(ctx)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(setup)
	if err != nil || u.Scheme+"://"+u.Host != public || u.Fragment == "" {
		t.Fatal("setup URL did not use the configured HTTPS origin")
	}
	enrollment := jsonBytes(t, map[string]string{"token": u.Fragment})
	request(http.MethodPost, "/identity/setup/begin", "worktrail.example", "127.0.0.1:1000",
		"http://backend:8472", "application/json", enrollment, http.StatusForbidden)
	begin := request(http.MethodPost, "/identity/setup/begin", "worktrail.example", "127.0.0.1:1000",
		public, "application/json", enrollment, http.StatusOK)
	cookies := begin.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly || !strings.HasPrefix(cookies[0].Name, "__Host-worktrail-") {
		t.Fatal("TLS termination did not receive a secure WebAuthn flow cookie")
	}

	fields := url.Values{"client_id": {"worktrail-cli"}, "resource": {"https://Worktrail.Example:443/mcp"}}
	device := request(http.MethodPost, "/device_authorization", "worktrail.example", "127.0.0.1:1000",
		"", "application/x-www-form-urlencoded", []byte(fields.Encode()), http.StatusOK)
	if got := decode[map[string]any](t, device)["verification_uri"]; got != public+"/device" {
		t.Fatalf("headless verification URL = %q", got)
	}
	fields.Set("resource", "http://localhost:8472/mcp")
	stale := request(http.MethodPost, "/device_authorization", "worktrail.example", "127.0.0.1:1000",
		"", "application/x-www-form-urlencoded", []byte(fields.Encode()), http.StatusBadRequest)
	if got := decode[map[string]any](t, stale)["error"]; got != "invalid_target" {
		t.Fatalf("stale profile returned %q", got)
	}
}
