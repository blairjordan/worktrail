package cli

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/blairjordan/worktrail/internal/testhttp"
)

type metadataOverrides struct {
	health, resource, issuer string
}

func serveMetadata(w http.ResponseWriter, r *http.Request, override metadataOverrides) {
	switch r.URL.Path {
	case "/healthz":
		if override.health != "" {
			io.WriteString(w, override.health)
		} else {
			io.WriteString(w, "ok\n")
		}
	case "/.well-known/oauth-protected-resource/mcp":
		w.Header().Set("Content-Type", "application/json")
		if override.resource != "" {
			io.WriteString(w, override.resource)
		} else {
			io.WriteString(w, `{"resource":"http://localhost/mcp","authorization_servers":["http://localhost"]}`)
		}
	case "/.well-known/oauth-authorization-server":
		w.Header().Set("Content-Type", "application/json")
		if override.issuer != "" {
			io.WriteString(w, override.issuer)
		} else {
			io.WriteString(w, `{"issuer":"http://localhost"}`)
		}
	default:
		http.NotFound(w, r)
	}
}

func runConnect(t *testing.T, dir string, client *http.Client, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	env := func(name string) string {
		switch name {
		case "WORKTRAIL_SERVER":
			return "http://localhost"
		case "WORKTRAIL_WORKSPACE":
			return "personal"
		}
		return ""
	}
	args = append([]string{"connect", "--dir", dir}, args...)
	err := run(t.Context(), args, strings.NewReader(""), &out, io.Discard, env, client)
	return out.String(), err
}

func readConnectedFile(t *testing.T, dir, relative string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, relative))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func assertMissing(t *testing.T, dir, relative string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(dir, relative)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s should be absent: %v", relative, err)
	}
}

func TestConnectPersistsAndReusesProjectBinding(t *testing.T) {
	dir := t.TempDir()
	server := testhttp.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveMetadata(w, r, metadataOverrides{})
	}))
	if err := os.Mkdir(filepath.Join(dir, ".cursor"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".cursor", "mcp.json"),
		[]byte(`{"mcpServers":{"existing":{"command":"tool"}}}`), 0644); err != nil {
		t.Fatal(err)
	}

	out, err := runConnect(t, dir, server.Client(), "--harness", "cursor", "--server", server.URL+"/", "--workspace", "project-team")
	if err != nil {
		t.Fatal(err)
	}
	original := readConnectedFile(t, dir, bindingPath)
	if original != "{\n  \"version\": 1,\n  \"server\": \"http://localhost\",\n  \"workspace\": \"project-team\"\n}\n" ||
		!strings.Contains(out, bindingPath) || !strings.Contains(out, "call brief in project-team") {
		t.Fatalf("unexpected binding or output: %s\n%s", original, out)
	}
	cursor := readConnectedFile(t, dir, ".cursor/mcp.json")
	if !strings.Contains(cursor, `"existing"`) || !strings.Contains(cursor, `"url": "http://localhost/mcp"`) {
		t.Fatalf("Cursor configuration lost existing settings or missed Worktrail: %s", cursor)
	}
	assertMissing(t, dir, ".cursor/hooks.json")
	assertMissing(t, dir, ".mcp.json")

	out, err = runConnect(t, dir, server.Client(), "--harness", "codex")
	if err != nil {
		t.Fatal(err)
	}
	if updated := readConnectedFile(t, dir, bindingPath); updated != original {
		t.Fatal("existing binding changed when connecting a second harness")
	}
	if rules := readConnectedFile(t, dir, "AGENTS.md"); !strings.Contains(rules, "project-team") {
		t.Fatalf("missing bound workspace in generated instructions: %s", rules)
	}
	if _, err := runConnect(t, dir, server.Client(), "--harness", "cursor", "--workspace", "other"); err == nil ||
		!strings.Contains(err.Error(), "already bound") {
		t.Fatalf("expected workspace rebinding conflict, got %v", err)
	}
	if _, err := runConnect(t, dir, server.Client(), "--harness", "cursor", "--server", "https://elsewhere.example"); err == nil ||
		!strings.Contains(err.Error(), "already bound") {
		t.Fatalf("expected server rebinding conflict, got %v", err)
	}
	if updated := readConnectedFile(t, dir, ".cursor/mcp.json"); updated != cursor {
		t.Fatal("a conflicting connect changed the harness settings")
	}
}

func TestConnectCheckIsNonmutating(t *testing.T) {
	dir := t.TempDir()
	server := testhttp.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveMetadata(w, r, metadataOverrides{})
	}))
	for _, flags := range [][]string{
		{"--check"}, {"--check", "--server", server.URL}, {"--check", "--workspace", "team"},
	} {
		if _, err := runConnect(t, dir, server.Client(), flags...); err == nil || !strings.Contains(err.Error(), "both --server and --workspace") {
			t.Fatalf("%v: expected explicit target, got %v", flags, err)
		}
	}
	if _, err := runConnect(t, dir, server.Client(), "--server", server.URL, "--workspace", "team"); err == nil ||
		!strings.Contains(err.Error(), "--harness") {
		t.Fatalf("expected explicit harness for installation, got %v", err)
	}
	out, err := runConnect(t, dir, server.Client(), "--check", "--server", server.URL, "--workspace", "team")
	if err != nil || !strings.Contains(out, "Verified Worktrail server") {
		t.Fatalf("nonmutating check failed: %v %s", err, out)
	}
	assertMissing(t, dir, ".worktrail")
	assertMissing(t, dir, ".codex")
}

func TestConnectVerifiesResourceAndIssuerBeforeWriting(t *testing.T) {
	for _, tc := range []struct {
		name     string
		override metadataOverrides
		message  string
	}{
		{"wrong service", metadataOverrides{health: "another service"}, "unexpected health"},
		{"wrong resource", metadataOverrides{resource: `{"resource":"http://localhost/wrong","authorization_servers":["http://localhost"]}`}, "unexpected MCP resource"},
		{"wrong advertised issuer", metadataOverrides{resource: `{"resource":"http://localhost/mcp","authorization_servers":["https://another.example"]}`}, "unexpected MCP resource"},
		{"wrong actual issuer", metadataOverrides{issuer: `{"issuer":"https://another.example"}`}, "unexpected OAuth issuer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			server := testhttp.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				serveMetadata(w, r, tc.override)
			}))
			if _, err := runConnect(t, dir, server.Client(), "--harness", "codex", "--server", server.URL, "--workspace", "team"); err == nil ||
				!strings.Contains(err.Error(), tc.message) {
				t.Fatalf("expected %s, got %v", tc.message, err)
			}
			assertMissing(t, dir, ".worktrail")
			assertMissing(t, dir, ".codex")
		})
	}
}

func TestConnectDoesNotFollowRedirects(t *testing.T) {
	var followed atomic.Bool
	dir := t.TempDir()
	server := testhttp.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
			return
		}
		followed.Store(true)
		io.WriteString(w, "ok")
	}))
	if _, err := runConnect(t, dir, server.Client(), "--check", "--server", server.URL, "--workspace", "team"); err == nil ||
		!strings.Contains(err.Error(), "HTTP 302") || followed.Load() {
		t.Fatalf("unexpected redirect outcome: %v, followed %t", err, followed.Load())
	}
	assertMissing(t, dir, ".worktrail")
}

func TestConnectCanResumeUsingOnlyBinding(t *testing.T) {
	dir := t.TempDir()
	server := testhttp.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveMetadata(w, r, metadataOverrides{})
	}))
	broken := []byte("unrelated settings with invalid syntax")
	if err := os.WriteFile(filepath.Join(dir, ".mcp.json"), broken, 0644); err != nil {
		t.Fatal(err)
	}
	_, err := runConnect(t, dir, server.Client(), "--harness", "claude-code", "--server", server.URL, "--workspace", "team")
	if err == nil || !strings.Contains(err.Error(), ".mcp.json") {
		t.Fatalf("expected an existing config conflict, got %v", err)
	}
	if current := readConnectedFile(t, dir, ".mcp.json"); current != string(broken) {
		t.Fatalf("existing conflicting file changed: %s", current)
	}
	if binding := readConnectedFile(t, dir, bindingPath); !strings.Contains(binding, `"workspace": "team"`) {
		t.Fatalf("binding was not recorded before installation: %s", binding)
	}
	assertMissing(t, dir, "CLAUDE.md")
	if err := os.WriteFile(filepath.Join(dir, ".mcp.json"), []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := runConnect(t, dir, server.Client(), "--harness", "claude-code"); err != nil {
		t.Fatal(err)
	}
	if rules := readConnectedFile(t, dir, "CLAUDE.md"); !strings.Contains(rules, "team") {
		t.Fatalf("resumed installation ignored the binding: %s", rules)
	}
	assertMissing(t, dir, ".claude/settings.json")
}

func TestConnectRefusesBindingSymlinks(t *testing.T) {
	for _, leaf := range []bool{false, true} {
		t.Run(map[bool]string{false: "directory", true: "file"}[leaf], func(t *testing.T) {
			dir, outside := t.TempDir(), t.TempDir()
			target := outside
			linked := filepath.Join(dir, ".worktrail")
			if leaf {
				target = filepath.Join(outside, "project.json")
				linked = filepath.Join(dir, bindingPath)
				if err := os.Mkdir(filepath.Dir(linked), 0755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(target, linked); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			if _, err := runConnect(t, dir, newHTTPClient(), "--harness", "codex", "--server", "http://localhost", "--workspace", "team"); err == nil ||
				!strings.Contains(err.Error(), bindingPath) {
				t.Fatalf("expected binding symlink rejection, got %v", err)
			}
			assertMissing(t, outside, "project.json")
			assertMissing(t, dir, ".codex")
		})
	}
}

func TestConcurrentConnectCannotReplaceAnotherBinding(t *testing.T) {
	dir := t.TempDir()
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, workspace := range []string{"team-one", "team-two"} {
		go func() {
			<-start
			results <- writeBinding(dir, projectBinding{Version: bindingVersion, Server: "http://localhost", Workspace: workspace})
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first != nil && second != nil || first == nil && second == nil {
		t.Fatalf("expected exactly one successful binding: %v, %v", first, second)
	}
	saved, found, err := readBinding(dir)
	if err != nil || !found || (saved.Workspace != "team-one" && saved.Workspace != "team-two") {
		t.Fatalf("missing complete winning binding: %+v, %v", saved, err)
	}
}

func TestConnectAcceptsEquivalentDefaultPortAndPreservesBinding(t *testing.T) {
	dir := t.TempDir()
	server := testhttp.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveMetadata(w, r, metadataOverrides{})
	}))
	configured := server.URL + ":80"
	if _, err := runConnect(t, dir, server.Client(), "--harness", "codex", "--server", configured, "--workspace", "team"); err != nil {
		t.Fatal(err)
	}
	binding := readConnectedFile(t, dir, bindingPath)
	if !strings.Contains(binding, configured) {
		t.Fatal("connect rewrote the original server spelling")
	}
	if _, err := runConnect(t, dir, server.Client(), "--check", "--server", server.URL); err != nil {
		t.Fatal(err)
	}
	if readConnectedFile(t, dir, bindingPath) != binding {
		t.Fatal("equivalent config check rewrote the project binding")
	}
	if _, err := runConnect(t, dir, server.Client(), "--check", "--server", server.URL+":8443"); err == nil {
		t.Fatal("a genuinely different port was accepted")
	}
}
