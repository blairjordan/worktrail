package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	bindingPath     = ".worktrail/project.json"
	bindingVersion  = 1
	maxMetadataSize = 64 << 10
)

type projectBinding struct {
	Version   int    `json:"version"`
	Server    string `json:"server"`
	Workspace string `json:"workspace"`
}

func connectProject(ctx context.Context, args []string, out, stderr io.Writer, httpClient *http.Client) error {
	var p profile
	var dir, harness, hookBinary string
	var hooks, check bool

	f := flag.NewFlagSet("connect", flag.ContinueOnError)
	f.SetOutput(stderr)
	f.StringVar(&p.Server, "server", "", "Worktrail server origin")
	f.StringVar(&p.Workspace, "workspace", "", "Workspace slug")
	f.StringVar(&dir, "dir", ".", "Project root")
	f.StringVar(&harness, "harness", "", "claude-code, cursor, codex, or all")
	f.BoolVar(&check, "check", false, "Verify the Worktrail server without writing project files")
	f.BoolVar(&hooks, "hooks", false, "Install session hooks for the selected harnesses")
	f.StringVar(&hookBinary, "hook-bin", "", "Path to worktrail when the harness PATH lacks it")
	f.StringVar(&p.DataDir, "data-dir", "", "Local outbox and credentials directory for hooks")
	if err := f.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("connect does not take positional arguments")
	}
	if (harness != "" || !check) && !slices.Contains([]string{"claude-code", "cursor", "codex", "all"}, harness) {
		return errors.New("connect requires --harness claude-code, cursor, codex, or all")
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("connect requires a project directory")
	}

	existing, found, err := readBinding(absolute)
	if err != nil {
		return err
	}
	explicit := make(map[string]bool)
	f.Visit(func(value *flag.Flag) { explicit[value.Name] = true })
	if explicit["server"] {
		p.Server, err = serverURL(p.Server)
		if err != nil {
			return err
		}
	}
	if explicit["workspace"] && !workspaceSlug.MatchString(p.Workspace) {
		return errors.New("workspace must be a lowercase slug up to 64 characters")
	}
	if found {
		if (explicit["server"] && !matchesServerEndpoint(existing.Server, p.Server, "")) ||
			(explicit["workspace"] && p.Workspace != existing.Workspace) {
			return bindingConflict(existing)
		}
		p.Server, p.Workspace = existing.Server, existing.Workspace
	} else if !explicit["server"] || !explicit["workspace"] {
		return errors.New("an unbound project requires both --server and --workspace")
	}

	p, hookBinary, err = projectHookOptions(f, p, hookBinary)
	if err != nil {
		return err
	}
	if err := verifyWorktrail(ctx, p.Server, httpClient); err != nil {
		return err
	}
	if check {
		_, err := fmt.Fprintf(out, "Verified Worktrail server %s.\nSelected workspace %s.\n", p.Server, p.Workspace)
		return err
	}
	if !found {
		binding := projectBinding{Version: bindingVersion, Server: p.Server, Workspace: p.Workspace}
		if err := writeBinding(absolute, binding); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, filepath.Join(absolute, bindingPath)); err != nil {
			return err
		}
	}
	if err := setupProject(absolute, harness, p, hooks, hookBinary, out); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Configured %s for workspace %s at %s.\n"+
		"Open the Worktrail MCP connection, complete browser approval if needed, and call brief in %s.\n",
		harness, p.Workspace, p.Server, p.Workspace)
	return err
}

// Resolve each unset target option from the closest project binding. Stop at
// the checkout root, including worktrees where .git is a file.
func applyBoundTarget(p *profile, flags *flag.FlagSet, env func(string) string) error {
	serverSet := env("WORKTRAIL_SERVER") != ""
	workspaceSet := env("WORKTRAIL_WORKSPACE") != ""
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "server":
			serverSet = true
		case "workspace":
			workspaceSet = true
		}
	})
	if serverSet && workspaceSet {
		return nil
	}

	dir, err := filepath.Abs(".")
	if err != nil {
		return err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	for {
		binding, found, err := readBinding(dir)
		if err != nil {
			return fmt.Errorf("read binding in %s: %w", dir, err)
		}
		if found {
			if !serverSet {
				if env("WORKTRAIL_TOKEN") != "" && p.Server != binding.Server {
					return errors.New("set --server or WORKTRAIL_SERVER to the trusted origin when using WORKTRAIL_TOKEN in a bound project")
				}
				p.Server = binding.Server
			}
			if !workspaceSet {
				origin, err := serverURL(p.Server)
				if err != nil {
					return err
				}
				if origin == binding.Server {
					p.Workspace = binding.Workspace
				}
			}
			return nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		dir = parent
	}
}

func readBinding(dir string) (projectBinding, bool, error) {
	var binding projectBinding
	data, _, err := readProjectFile(dir, bindingPath)
	if err != nil {
		return binding, false, fmt.Errorf("%s: %w", bindingPath, err)
	}
	if data == nil {
		return binding, false, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&binding); err != nil {
		return binding, false, fmt.Errorf("%s: invalid project binding", bindingPath)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return binding, false, fmt.Errorf("%s: invalid project binding", bindingPath)
	}
	if binding.Version != bindingVersion {
		return binding, false, fmt.Errorf("%s: unsupported project binding version %d", bindingPath, binding.Version)
	}
	server, err := serverURL(binding.Server)
	if err != nil || server != binding.Server || !workspaceSlug.MatchString(binding.Workspace) {
		return binding, false, fmt.Errorf("%s: invalid server or workspace", bindingPath)
	}
	return binding, true, nil
}

func bindingConflict(binding projectBinding) error {
	return fmt.Errorf("project is already bound to %s in workspace %s", binding.Server, binding.Workspace)
}

// Write a complete binding without replacing one another process created first.
// Record the target before installing configuration so a partial install can resume.
func writeBinding(dir string, binding projectBinding) error {
	dirPath := filepath.Join(dir, ".worktrail")
	if err := os.Mkdir(dirPath, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(dirPath)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New(".worktrail must be a real directory")
	}
	root, err := os.OpenRoot(dirPath)
	if err != nil {
		return err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return errors.New(".worktrail changed during installation")
	}
	var body bytes.Buffer
	if err := printJSON(&body, binding); err != nil {
		return err
	}
	tmp := ".project-" + rand.Text()
	file, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, writeErr := file.Write(body.Bytes())
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	if err := root.Link(tmp, "project.json"); errors.Is(err, os.ErrExist) {
		existing, found, err := readBinding(dir)
		if err != nil {
			return err
		}
		if found && existing == binding {
			return nil
		}
		if found {
			return bindingConflict(existing)
		}
		return errors.New("project binding changed during installation; retry")
	} else if err != nil {
		return fmt.Errorf("record project binding: %w", err)
	}
	return nil
}

func verifyWorktrail(ctx context.Context, server string, httpClient *http.Client) error {
	client := *httpClient
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	get := func(path string) ([]byte, error) {
		endpoint := server + path
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("could not reach %s: %w", endpoint, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%s returned HTTP %d", endpoint, resp.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataSize+1))
		if err != nil || len(body) > maxMetadataSize {
			return nil, fmt.Errorf("could not read valid response from %s", endpoint)
		}
		return body, nil
	}
	health, err := get("/healthz")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(health)) != "ok" {
		return fmt.Errorf("unexpected health response from %s/healthz", server)
	}
	const resourcePath = "/.well-known/oauth-protected-resource/mcp"
	metadata, err := get(resourcePath)
	if err != nil {
		return err
	}
	var resource struct {
		Resource string   `json:"resource"`
		Issuers  []string `json:"authorization_servers"`
	}
	if json.Unmarshal(metadata, &resource) != nil || !matchesServerEndpoint(server, resource.Resource, "/mcp") ||
		len(resource.Issuers) != 1 || !matchesServerEndpoint(server, resource.Issuers[0], "") {
		return fmt.Errorf("unexpected MCP resource or OAuth issuer at %s%s", server, resourcePath)
	}
	const issuerPath = "/.well-known/oauth-authorization-server"
	metadata, err = get(issuerPath)
	if err != nil {
		return err
	}
	var authorizationServer struct {
		Issuer string `json:"issuer"`
	}
	if json.Unmarshal(metadata, &authorizationServer) != nil || !matchesServerEndpoint(server, authorizationServer.Issuer, "") {
		return fmt.Errorf("unexpected OAuth issuer at %s%s", server, issuerPath)
	}
	return nil
}

// Match the endpoint path exactly and allow equivalent default-port spellings
// for the configured origin. Reject URL components that could change its target.
func matchesServerEndpoint(server, endpoint, path string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && u.User == nil && u.Opaque == "" && u.EscapedPath() == path &&
		u.RawQuery == "" && !u.ForceQuery && !strings.Contains(endpoint, "#") && sameServerOrigin(server, u)
}
