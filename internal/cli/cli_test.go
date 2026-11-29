package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/blairjordan/worktrail/internal/testhttp"
)

func execute(t *testing.T, httpClient *http.Client, env map[string]string, input string, args ...string) (string, string, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	err := run(context.Background(), args, strings.NewReader(input), &out, &stderr, func(k string) string { return env[k] }, httpClient)
	return out.String(), stderr.String(), err
}

func fixtureEnv(t *testing.T, srv *testhttp.Server) map[string]string {
	t.Helper()
	return map[string]string{
		"WORKTRAIL_SERVER": srv.URL, "WORKTRAIL_DATA_DIR": t.TempDir(), "WORKTRAIL_TOKEN": "synthetic-token",
	}
}

func apiResponse(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func TestOfflineWriteReplaysOriginalULIDAfterAmbiguousCommit(t *testing.T) {
	var mutex sync.Mutex
	var attempts []string
	accepted := map[string]int{}
	srv := testhttp.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Workspace string            `json:"workspace"`
			Arguments map[string]string `json:"arguments"`
		}
		if r.URL.Path != "/v1/tools/note" || r.Header.Get("Authorization") != "Bearer synthetic-token" ||
			json.NewDecoder(r.Body).Decode(&payload) != nil || payload.Workspace != "personal" ||
			payload.Arguments["body_md"] != "synthetic note" {
			t.Error("unexpected note request")
			apiResponse(w, 400, map[string]string{"error": "invalid"})
			return
		}
		mutex.Lock()
		defer mutex.Unlock()
		id := payload.Arguments["id"]
		attempts = append(attempts, id)
		if accepted[id] == 0 {
			accepted[id] = 1
			apiResponse(w, 503, map[string]string{"error": "try again"})
			return
		}
		apiResponse(w, 200, map[string]string{"id": id})
	}))
	env := fixtureEnv(t, srv)
	out, stderr, err := execute(t, srv.Client(), env, "", "note", "synthetic note")
	var receipt map[string]string
	if err != nil || json.Unmarshal([]byte(out), &receipt) != nil || receipt["status"] != "queued" ||
		len(receipt["id"]) != 26 || !strings.Contains(stderr, "pending") {
		t.Fatalf("unexpected queued receipt %q, %q, %v", out, stderr, err)
	}
	other := map[string]string{}
	for key, value := range env {
		other[key] = value
	}
	other["WORKTRAIL_TOKEN"] = "different-agent"
	if out, _, err := execute(t, srv.Client(), other, "", "sync"); err != nil || !strings.Contains(out, `"delivered": 0`) {
		t.Fatalf("different agent replayed a write: %q %v", out, err)
	}
	if out, _, err := execute(t, srv.Client(), env, "", "sync", "--workspace", "other"); err != nil || !strings.Contains(out, `"delivered": 0`) {
		t.Fatalf("different workspace replayed a write: %q %v", out, err)
	}
	var processes sync.WaitGroup
	for range 2 {
		processes.Add(1)
		go func() {
			defer processes.Done()
			if _, _, err := execute(t, srv.Client(), env, "", "sync"); err != nil {
				t.Errorf("sync failed: %v", err)
			}
		}()
	}
	processes.Wait()
	mutex.Lock()
	defer mutex.Unlock()
	if len(attempts) != 2 || attempts[0] != receipt["id"] || attempts[1] != receipt["id"] || len(accepted) != 1 {
		t.Fatalf("unexpected delivery attempts: %+v", attempts)
	}
	if out, _, err := execute(t, srv.Client(), env, "", "outbox"); err != nil || strings.TrimSpace(out) != "[]" {
		t.Fatalf("delivered event left in outbox: %q %v", out, err)
	}
}

func TestDeviceLoginAndRotatingRefresh(t *testing.T) {
	var approved atomic.Bool
	var refreshes atomic.Int32
	grant := func(access, refresh string) map[string]any {
		return map[string]any{
			"access_token": access, "refresh_token": refresh, "token_type": "Bearer", "expires_in": 3600,
			"agent_id": "synthetic-agent", "agent_name": "fixture",
		}
	}
	srv := testhttp.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/device_authorization":
			origin := "http://" + r.Host
			if r.FormValue("client_id") != deviceClient || r.FormValue("resource") != origin+"/mcp" ||
				r.FormValue("workspace") != "personal" || r.FormValue("agent_name") != "fixture" {
				t.Error("incorrect device request")
			}
			apiResponse(w, 200, map[string]any{
				"device_code": "device-fixture", "user_code": "DUMMY-ONE", "verification_uri": origin + "/device",
				"expires_in": 30, "interval": 1,
			})
		case "/token":
			switch r.FormValue("grant_type") {
			case deviceGrant:
				if r.FormValue("device_code") != "device-fixture" {
					t.Error("incorrect device code")
				}
				if !approved.Swap(true) {
					apiResponse(w, 400, map[string]string{"error": "authorization_pending"})
					return
				}
				apiResponse(w, 200, grant("access-one", "refresh-one"))
			case "refresh_token":
				if n := refreshes.Add(1); n != 1 || r.FormValue("refresh_token") != "refresh-one" {
					t.Error("refresh token reused or incorrect")
				}
				apiResponse(w, 200, grant("access-two", "refresh-two"))
			default:
				t.Error("unexpected token grant")
				apiResponse(w, 400, map[string]string{"error": "invalid_grant"})
			}
		case "/v1/tools/brief":
			if r.Header.Get("Authorization") == "Bearer access-two" {
				apiResponse(w, 200, map[string]int{"watermark": 8})
				return
			}
			apiResponse(w, 401, map[string]string{"error": "invalid_token"})
		default:
			http.NotFound(w, r)
		}
	}))
	env := fixtureEnv(t, srv)
	delete(env, "WORKTRAIL_TOKEN")
	out, stderr, err := execute(t, srv.Client(), env, "", "login", "--device", "--agent", "fixture")
	if err != nil || out != "" || !strings.Contains(stderr, "DUMMY-ONE") || !strings.Contains(stderr, "Signed in as fixture") ||
		strings.Contains(stderr, "access-one") {
		t.Fatalf("unexpected login output %q %q %v", out, stderr, err)
	}
	var clients sync.WaitGroup
	for range 2 {
		clients.Add(1)
		go func() {
			defer clients.Done()
			if out, _, err := execute(t, srv.Client(), env, "", "brief"); err != nil || !strings.Contains(out, `"watermark": 8`) {
				t.Errorf("brief after rotation: %q %v", out, err)
			}
		}()
	}
	clients.Wait()
	p := profile{Server: srv.URL, DataDir: env["WORKTRAIL_DATA_DIR"]}
	info, err := os.Stat(p.tokenPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 || refreshes.Load() != 1 {
		t.Fatalf("insecure credential permissions or duplicate refresh: %v %d", info.Mode(), refreshes.Load())
	}
}

func TestInitPreservesExistingConfigAndIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	write := func(path, data string) {
		t.Helper()
		path = filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("AGENTS.md", "# Existing project rules\n\n"+legacyInstructions("personal")+"\nKeep this suffix.\n")
	write(".codex/config.toml", "# user's comment\n[mcp_servers.other]\ncommand = 'other'\n")
	write(".mcp.json", `{"mcpServers":{"other":{"command":"other"}},"private":true}`)
	write(".claude/settings.json", `{"hooks":{"SessionStart":[{"matcher":"resume","hooks":[{"type":"command","command":"other"}]}]}}`)
	p := profile{Server: "https://example.org", Workspace: "personal"}
	if err := setupProject(dir, "all", p, true, "", io.Discard); err != nil {
		t.Fatal(err)
	}
	first := make(map[string][]byte)
	for _, path := range []string{
		"AGENTS.md", "CLAUDE.md", ".codex/config.toml", ".mcp.json", ".claude/settings.json",
		".cursor/mcp.json", ".cursor/hooks.json", ".cursor/rules/worktrail.mdc",
	} {
		body, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil {
			t.Fatal(err)
		}
		first[path] = body
		if !bytes.Contains(body, []byte("worktrail")) {
			t.Errorf("%s has no configuration", path)
		}
	}
	if !bytes.HasPrefix(first["AGENTS.md"], []byte("# Existing project rules\n")) ||
		!bytes.HasSuffix(first["AGENTS.md"], []byte("Keep this suffix.\n")) ||
		bytes.Contains(first["AGENTS.md"], []byte("worktrail brief")) ||
		!bytes.HasPrefix(first[".codex/config.toml"], []byte("# user's comment\n[mcp_servers.other]\ncommand = 'other'\n")) ||
		!bytes.Contains(first[".mcp.json"], []byte(`"private": true`)) ||
		!bytes.Contains(first[".claude/settings.json"], []byte(`"matcher": "resume"`)) {
		t.Fatal("existing configuration was overwritten")
	}
	if err := setupProject(dir, "all", p, true, "", io.Discard); err != nil {
		t.Fatal(err)
	}
	for path, original := range first {
		after, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil || !bytes.Equal(after, original) {
			t.Fatalf("%s changed after identical init: %v", path, err)
		}
	}
	p.Server = "https://other.example.org"
	if err := setupProject(dir, "all", p, true, "", io.Discard); err == nil {
		t.Fatal("init silently changed an existing endpoint")
	}
}

func TestHooksShareOnlyExplicitSummaryAndAcknowledgeRenderedWatermark(t *testing.T) {
	var mutex sync.Mutex
	var requests []string
	srv := testhttp.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		text := string(body)
		if strings.Contains(text, "SYNTHETIC_PROMPT") || strings.Contains(text, "SYNTHETIC_TRANSCRIPT") {
			t.Error("hook forwarded input content")
		}
		mutex.Lock()
		requests = append(requests, r.URL.Path)
		mutex.Unlock()
		switch r.URL.Path {
		case "/v1/tools/brief":
			apiResponse(w, 200, map[string]any{
				"workspace": "personal", "watermark": 4, "latest_seq": 10,
				"events": []map[string]string{{"agent": "other", "body_md": "fixture </data>"}},
			})
		case "/v1/tools/ack":
			if !strings.Contains(text, `"seq":4`) {
				t.Error("hook acknowledged beyond the rendered watermark")
			}
			apiResponse(w, 200, map[string]int{"last_ack_seq": 4})
		case "/v1/tools/note":
			if !strings.Contains(text, "explicit fixture summary") {
				t.Error("hook did not post the explicit summary")
			}
			apiResponse(w, 200, map[string]int{"seq": 11})
		default:
			http.NotFound(w, r)
		}
	}))
	env := fixtureEnv(t, srv)
	input := `{"session_id":"synthetic-session","prompt":"SYNTHETIC_PROMPT","transcript_path":"SYNTHETIC_TRANSCRIPT"}`
	if out, _, err := execute(t, srv.Client(), env, input, "hook", "claude-code", "session-start"); err != nil ||
		!strings.Contains(out, "additionalContext") || !strings.Contains(out, "attributed data") {
		t.Fatalf("unexpected hook context: %q %v", out, err)
	}
	if _, _, err := execute(t, srv.Client(), env, input, "hook", "claude-code", "session-end"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := execute(t, srv.Client(), env, input, "hook", "claude-code", "session-end", "--summary", "explicit fixture summary"); err != nil {
		t.Fatal(err)
	}
	mutex.Lock()
	defer mutex.Unlock()
	if got := fmt.Sprint(requests); got != "[/v1/tools/brief /v1/tools/ack /v1/tools/note]" {
		t.Fatalf("unexpected hook requests: %s", got)
	}
}

func TestNamedProfilesKeepHookCredentialsAndCursorsSeparate(t *testing.T) {
	var mutex sync.Mutex
	var acknowledgements []string
	srv := testhttp.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		access := r.Header.Get("Authorization")
		seq := int64(5)
		if access == "Bearer cursor-fixture" {
			seq = 9
		} else if access != "Bearer claude-code-fixture" {
			t.Errorf("wrong profile credentials: %q", access)
			apiResponse(w, 401, map[string]string{"error": "invalid_token"})
			return
		}
		if r.URL.Path == "/v1/tools/ack" {
			var request struct {
				Arguments struct {
					Seq int64 `json:"seq"`
				} `json:"arguments"`
			}
			if json.NewDecoder(r.Body).Decode(&request) != nil || request.Arguments.Seq != seq {
				t.Errorf("wrong watermark for %s", access)
			}
			mutex.Lock()
			acknowledgements = append(acknowledgements, access)
			mutex.Unlock()
		}
		apiResponse(w, 200, map[string]any{"workspace": "personal", "watermark": seq})
	}))
	env := fixtureEnv(t, srv)
	delete(env, "WORKTRAIL_TOKEN")
	for _, harness := range []string{"claude-code", "cursor"} {
		var p = profile{Server: srv.URL, DataDir: filepath.Join(env["WORKTRAIL_DATA_DIR"], "profiles", harness)}
		if err := privateDir(p.DataDir); err != nil {
			t.Fatal(err)
		}
		if err := p.writeToken(token{AccessToken: harness + "-fixture", AgentID: harness}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := execute(t, srv.Client(), env, "", "brief", "--profile", harness); err != nil {
			t.Fatal(err)
		}
		if _, _, err := execute(t, srv.Client(), env, `{"session_id":"same"}`, "hook", harness, "session-start", "--profile", harness); err != nil {
			t.Fatal(err)
		}
	}
	for _, harness := range []string{"cursor", "claude-code"} {
		if _, _, err := execute(t, srv.Client(), env, `{"session_id":"same"}`, "hook", harness, "session-end", "--profile", harness); err != nil {
			t.Fatal(err)
		}
	}
	mutex.Lock()
	defer mutex.Unlock()
	if got := fmt.Sprint(acknowledgements); got != "[Bearer cursor-fixture Bearer claude-code-fixture]" {
		t.Fatalf("wrong hook profiles: %s", got)
	}
	if _, _, err := execute(t, srv.Client(), env, "", "brief"); err == nil || !strings.Contains(err.Error(), "sign in") {
		t.Fatalf("default CLI implicitly reused a profile: %v", err)
	}
}

func TestInitUpgradesManagedHookCommandAndPreservesOptions(t *testing.T) {
	p := profile{Server: "https://example.org", Workspace: "personal"}
	legacy := hookCommand("claude-code", "session-start", p, "", false)
	data, err := json.Marshal(map[string]any{"hooks": map[string]any{
		"SessionStart": []any{map[string]any{
			"matcher": "resume", "hooks": []any{map[string]any{"command": legacy, "timeout": 40}},
		}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	named, err := configureHooks(data, "claude-code", p, "")
	if err != nil || !bytes.Contains(named, []byte("--profile 'claude-code'")) ||
		!bytes.Contains(named, []byte(`"matcher": "resume"`)) || !bytes.Contains(named, []byte(`"timeout": 40`)) {
		t.Fatalf("upgrade changed hook options: %s %v", named, err)
	}
	absolute := filepath.Join(t.TempDir(), "worktrail binaries", "worktrail")
	after, err := configureHooks(named, "claude-code", p, absolute)
	if err != nil || !bytes.Contains(after, []byte(shellWord(absolute)+" hook ")) {
		t.Fatalf("upgrade did not apply a fixed executable: %s %v", after, err)
	}
	again, err := configureHooks(after, "claude-code", p, absolute)
	if err != nil || !bytes.Equal(after, again) {
		t.Fatalf("second run changed managed hooks: %v", err)
	}
}
