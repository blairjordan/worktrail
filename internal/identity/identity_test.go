package identity

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	_ "modernc.org/sqlite"
)

func testService(t *testing.T) (*Service, *http.ServeMux) {
	t.Helper()
	db, err := sql.Open("sqlite", t.TempDir()+"/identity.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s, err := New(context.Background(), db, "sqlite", "https://passkeys.example.com")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.Register(mux)
	return s, mux
}

func setupToken(t *testing.T, s *Service) string {
	t.Helper()
	link, err := s.PrepareSetup(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(link)
	if err != nil || !validSecret(u.Fragment) || u.Query().Get("token") != "" {
		t.Fatalf("expected setup token in a URL fragment")
	}
	return u.Fragment
}

func TestSetupRotatesAndIsConsumedAtomically(t *testing.T) {
	ctx := context.Background()
	s, _ := testService(t)
	initial := setupToken(t, s)
	e, err := s.pendingEnrollment(ctx, digest(initial), true)
	if err != nil {
		t.Fatal(err)
	}
	next := setupToken(t, s)
	replacement, err := s.pendingEnrollment(ctx, digest(next), true)
	if err != nil || replacement.id != e.id || next == initial {
		t.Fatalf("setup did not rotate with a stable user identity: %v", err)
	}
	key := &webauthn.Credential{ID: []byte("test credential")}
	if _, err := s.completeEnrollment(ctx, e, digest(initial), key, ""); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old setup code was accepted: %v", err)
	}
	token, err := s.completeEnrollment(ctx, replacement, digest(next), key, "")
	if err != nil || !validSecret(token) {
		t.Fatalf("could not consume valid setup: %v", err)
	}
	if _, err := s.completeEnrollment(ctx, replacement, digest(next), key, ""); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("same setup code consumed twice: %v", err)
	}
	if link, err := s.PrepareSetup(ctx); link != "" || err != nil {
		t.Fatalf("setup reopened after enrollment: %v", err)
	}
	r := httptest.NewRequest(http.MethodGet, s.origin+"/account", nil)
	r.AddCookie(&http.Cookie{Name: s.cookieName("session"), Value: token})
	p, ok := s.Authenticate(r)
	if !ok || p.ID != e.id || !p.Owner || !validSecret(p.CSRF) {
		t.Fatal("owner session did not authenticate")
	}

	// Session persistence and expiration are independent of the HTTP process.
	reopened, err := New(ctx, s.db, "sqlite", s.origin)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reopened.Authenticate(r); !ok {
		t.Fatal("owner session was lost on reinitialization")
	}
	originalNow := s.now()
	reopened.now = func() time.Time { return originalNow.Add(sessionLifetime + time.Minute) }
	if _, ok := reopened.Authenticate(r); ok {
		t.Fatal("expired owner session was accepted")
	}
}

func TestCeremonyRequiresOriginAndIsSingleUse(t *testing.T) {
	s, mux := testService(t)
	token := setupToken(t, s)
	post := func(path, origin, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, s.origin+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}

	begin := "/identity/setup/begin"
	finish := "/identity/setup/finish"
	if w := post(begin, "https://another.example.com", `{"token":"`+token+`"}`, nil); w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin setup returned %d", w.Code)
	}
	w := post(begin, s.origin, `{"token":"`+token+`"}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("setup begin returned %d: %s", w.Code, w.Body.String())
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != "__Host-worktrail-flow" || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected flow cookie attributes: %v", cookies)
	}
	flow := cookies[0]
	if w = post(finish, "https://another.example.com", "{}", flow); w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin finish returned %d", w.Code)
	}
	if w = post("/identity/login/finish", s.origin, "{}", flow); w.Code != http.StatusBadRequest {
		t.Fatalf("registration challenge accepted in sign-in: %d", w.Code)
	}
	if w = post(finish, s.origin, "{}", flow); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "could not be registered") {
		t.Fatalf("invalid registration returned %d: %s", w.Code, w.Body.String())
	}
	if w = post(finish, s.origin, "{}", flow); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "request expired") {
		t.Fatalf("replayed registration returned %d: %s", w.Code, w.Body.String())
	}
	if _, err := s.pendingEnrollment(context.Background(), digest(token), true); err != nil {
		t.Fatalf("invalid proof consumed the setup link: %v", err)
	}
}

func TestInviteAndLogoutRequireOwnerAndCSRF(t *testing.T) {
	ctx := context.Background()
	s, mux := testService(t)
	s.SetInviteProvisioner(func(context.Context, string, string, string) error { return nil })
	s.SetInviteAuthorizer(func(_ context.Context, _, workspace string) error {
		if workspace != "team" {
			return errors.New("workspace unavailable")
		}
		return nil
	})
	setup := setupToken(t, s)
	e, err := s.pendingEnrollment(ctx, digest(setup), true)
	if err != nil {
		t.Fatal(err)
	}
	ownerSession, err := s.completeEnrollment(ctx, e, digest(setup), &webauthn.Credential{ID: []byte("owner")}, "")
	if err != nil {
		t.Fatal(err)
	}
	request := func(path, token, origin string, body url.Values) *http.Request {
		r := httptest.NewRequest(http.MethodPost, s.origin+path, strings.NewReader(body.Encode()))
		r.AddCookie(&http.Cookie{Name: s.cookieName("session"), Value: token})
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return r
	}
	p, ok := s.Authenticate(request("/account", ownerSession, s.origin, nil))
	if !ok {
		t.Fatal("owner session invalid")
	}
	invite := func(workspace, csrf, token, origin string) *httptest.ResponseRecorder {
		r := request("/account/invite", token, origin, url.Values{
			"workspace": {workspace}, "name": {"Teammate"}, "csrf": {csrf},
		})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	for _, attempt := range [][3]string{{"team", "", s.origin}, {"personal", p.CSRF, s.origin}, {"team", p.CSRF, "https://another.example.com"}} {
		if w := invite(attempt[0], attempt[1], ownerSession, attempt[2]); w.Code != http.StatusForbidden {
			t.Fatalf("unauthorized invitation returned %d", w.Code)
		}
	}
	w := invite("team", p.CSRF, ownerSession, s.origin)
	if w.Code != http.StatusCreated {
		t.Fatalf("authorized invitation returned %d: %s", w.Code, w.Body.String())
	}
	_, suffix, found := strings.Cut(w.Body.String(), "/invite#")
	if !found || len(suffix) < 43 {
		t.Fatal("invitation link was not rendered")
	}
	code := suffix[:43]
	invited, err := s.pendingEnrollment(ctx, digest(code), false)
	if err != nil || invited.owner || invited.workspace != "team" || invited.role != "member" {
		t.Fatalf("unexpected invitation scope: %v", err)
	}
	memberSession, err := s.completeEnrollment(ctx, invited, digest(code), &webauthn.Credential{ID: []byte("member")}, "")
	if err != nil {
		t.Fatal(err)
	}
	member, ok := s.Authenticate(request("/account", memberSession, s.origin, nil))
	if !ok || member.Owner {
		t.Fatal("incorrect member session")
	}
	if w := invite("team", member.CSRF, memberSession, s.origin); w.Code != http.StatusForbidden {
		t.Fatalf("member can issue invitations: %d", w.Code)
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, request("/logout", ownerSession, s.origin, url.Values{"csrf": {p.CSRF}}))
	if w.Code != http.StatusSeeOther {
		t.Fatalf("logout returned %d: %s", w.Code, w.Body.String())
	}
	if _, ok := s.Authenticate(request("/account", ownerSession, s.origin, nil)); ok {
		t.Fatal("logged-out cookie still authenticates")
	}
}

func TestReturnPath(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"/authorize?request=example%20agent": "/authorize?request=example%20agent",
		"https://another.example.com/":       "/",
		"//another.example.com/":             "/",
		"/%2fanother.example.com/":           "/",
		"/%5canother.example.com/":           "/",
		"":                                   "/",
	} {
		if got := returnPath(raw); got != want {
			t.Errorf("returnPath(%q) = %q, want %q", raw, got, want)
		}
	}
}
