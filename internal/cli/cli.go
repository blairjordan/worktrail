package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/oklog/ulid/v2"
)

const maxInputBytes = 128 << 10

var workspaceSlug = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$`)

type option struct {
	flag string
	key  string
	kind string
}

type command struct {
	options    []option
	positional string
	required   []string
	event      bool
}

var noteCommand = command{options: []option{{"body", "body_md", ""}, {"headline", "headline", ""}}, positional: "body_md", required: []string{"body_md"}, event: true}

var commands = map[string]command{
	"brief":           {options: []option{{"limit", "limit", "int"}, {"token-budget", "token_budget", "int"}}},
	"ack":             {options: []option{{"seq", "seq", "int"}}, positional: "seq", required: []string{"seq"}},
	"report_progress": noteCommand,
	"note":            noteCommand,
	"decide":          {options: []option{{"decision-id", "decision_id", ""}, {"title", "title", ""}, {"rationale", "rationale", ""}, {"supersedes", "supersedes", ""}, {"status", "status", ""}}, required: []string{"title", "rationale"}, event: true},
	"inbox":           {},
	"search":          {options: []option{{"query", "query", ""}, {"limit", "limit", "int"}, {"after", "after", "int"}}, positional: "query", required: []string{"query"}},
	"event_detail":    {options: []option{{"event-id", "event_id", ""}, {"seq", "seq", "int"}, {"offset", "offset", "int"}}, positional: "event_id"},
	"events":          {options: []option{{"after", "after", "int"}, {"limit", "limit", "int"}}},
	"message":         {options: []option{{"body", "body_md", ""}}, positional: "body_md", required: []string{"body_md"}, event: true},
	"redact":          {options: []option{{"event-id", "event_id", ""}}, positional: "event_id", required: []string{"event_id"}, event: true},
	"intent":          {options: []option{{"intent-id", "intent_id", ""}, {"status", "status", ""}, {"body", "body_md", ""}, {"data", "data", "json"}}, required: []string{"status"}, event: true},
	"task_claim": {
		options: []option{{"task-id", "task_id", ""}, {"version", "version", "int"}, {"lease-seconds", "lease_seconds", "int"}}, positional: "task_id", required: []string{"task_id", "version"}, event: true,
	},
	"task_update": {
		options: []option{{"task-id", "task_id", ""}, {"version", "version", "int"}, {"title", "title", ""}, {"state", "state", ""}, {"refs", "refs", "json"}}, event: true,
	},
	"handoff": {
		options:  []option{{"handoff-id", "handoff_id", ""}, {"to-agent", "to_agent", ""}, {"title", "title", ""}, {"context", "context_md", ""}, {"refs", "refs", "json"}, {"expires-in-seconds", "expires_in_seconds", "int"}},
		required: []string{"title", "context_md"}, event: true,
	},
	"handoff_respond": {
		options:    []option{{"handoff-id", "handoff_id", ""}, {"status", "status", ""}, {"result", "result_md", ""}},
		positional: "handoff_id", required: []string{"handoff_id", "status"}, event: true,
	},
	"handoff_allow": {
		options: []option{{"senders", "senders", "json"}}, required: []string{"senders"}, event: true,
	},
	"decision": {options: []option{{"decision-id", "decision_id", ""}}, positional: "decision_id", required: []string{"decision_id"}},
}

const usage = `Usage: worktrail <command> [flags]

  login --device          Sign in to the CLI
  connect --harness NAME Bind a project and configure its MCP client
  init --harness NAME    Set up claude-code, cursor, codex, or all
  brief                  Read the current brief and its acknowledgment watermark
  ack SEQ                Acknowledge progress through a sequence
  report_progress TEXT   Share a checkpoint while work is underway
  note TEXT              Share a note
  decide                 Record a decision
  task_claim             Claim a task at an expected version
  task_update            Create or update a task
  handoff                Send a handoff
  inbox                  List incoming handoffs
  handoff_respond        Respond to a handoff
  handoff_allow          Set the permitted handoff senders
  search QUERY           Search shared state
  event_detail            Read one event by ID or --seq, continuing with --offset
  events                 List recent events
  decision ID            Get a decision
  message TEXT           Share a message
  intent                 Record a work intent
  redact ID              Redact an event
  sync                   Replay pending writes for the active workspace
  outbox                 Inspect local delivery status
  agents list            List agents visible in this workspace
  agents revoke ID       Revoke an agent's access
  hook HARNESS EVENT     Run a harness lifecycle hook

Options shared by commands: --server, --workspace, --data-dir.
Use --profile to select a separate set of CLI credentials and pending writes.
Run worktrail <command> --help for command flags. Put flags before positional arguments.
`

func Run(args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return run(ctx, args, os.Stdin, os.Stdout, os.Stderr, os.Getenv, newHTTPClient())
}

func configured(env func(string) string, key, fallback string) string {
	if value := env(key); value != "" {
		return value
	}
	return fallback
}

func projectHookOptions(f *flag.FlagSet, p profile, hookBinary string) (profile, string, error) {
	// Only embed an explicit path. Otherwise hooks resolve it on each machine.
	var dataDir string
	f.Visit(func(value *flag.Flag) {
		if value.Name == "data-dir" {
			dataDir = p.DataDir
		}
	})
	var err error
	if dataDir != "" {
		dataDir, err = filepath.Abs(dataDir)
		if err != nil {
			return p, "", err
		}
	}
	p.DataDir = dataDir
	if hookBinary != "" {
		hookBinary, err = filepath.Abs(hookBinary)
		if err != nil {
			return p, "", err
		}
		info, err := os.Stat(hookBinary)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			return p, "", errors.New("--hook-bin must point to an executable file")
		}
	}
	return p, hookBinary, nil
}

func run(ctx context.Context, args []string, in io.Reader, out, stderr io.Writer, env func(string) string, httpClient *http.Client) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		_, err := io.WriteString(out, usage)
		return err
	}

	name := strings.ReplaceAll(args[0], "-", "_")
	if name == "connect" {
		return connectProject(ctx, args[1:], out, stderr, httpClient)
	}
	spec, tool := commands[name]
	args = args[1:]
	var harness, event, agentAction string
	if name == "agents" {
		if len(args) == 0 || (args[0] != "list" && args[0] != "revoke") {
			return errors.New("usage: worktrail agents <list|revoke> [flags] [ID]")
		}
		agentAction, args = args[0], args[1:]
	}
	if name == "hook" {
		if len(args) < 2 {
			return errors.New("usage: worktrail hook <codex|claude-code|cursor> <session-start|session-end>")
		}
		harness, event, args = args[0], args[1], args[2:]
		if harness != "claude-code" && harness != "cursor" && harness != "codex" {
			return errors.New("unknown hook harness")
		}
		if event != "session-start" && (event != "session-end" || harness == "codex") {
			return errors.New("unknown lifecycle event")
		}
	}

	p := profile{
		Server:    configured(env, "WORKTRAIL_SERVER", "http://localhost:8472"),
		Workspace: configured(env, "WORKTRAIL_WORKSPACE", "personal"),
		DataDir:   env("WORKTRAIL_DATA_DIR"),
	}
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(stderr)
	f.StringVar(&p.Server, "server", p.Server, "Worktrail server origin")
	f.StringVar(&p.Workspace, "workspace", p.Workspace, "Workspace slug")
	f.StringVar(&p.DataDir, "data-dir", p.DataDir, "Local outbox and credentials directory")
	var jsonInput, scope, agent, dir, summary, profileName, hookBinary string
	if name != "init" {
		f.StringVar(&profileName, "profile", env("WORKTRAIL_PROFILE"), "Local credential and outbox profile")
	}
	var hooks, device bool
	switch name {
	case "login":
		f.BoolVar(&device, "device", true, "Use browser approval with a device code")
		f.StringVar(&scope, "scope", scopeDefault(), "Space-separated OAuth scopes")
		f.StringVar(&agent, "agent", "", "Suggested agent name at consent")
	case "init":
		f.StringVar(&harness, "harness", "all", "claude-code, cursor, codex, or all")
		f.StringVar(&dir, "dir", ".", "Project root")
		f.BoolVar(&hooks, "hooks", false, "Install session hooks for the selected harnesses")
		f.StringVar(&hookBinary, "hook-bin", "", "Path to worktrail when the harness PATH lacks it")
	case "hook":
		f.StringVar(&summary, "summary", "", "Explicit summary to share at session end")
	case "sync", "outbox", "agents":
	default:
		if !tool {
			return fmt.Errorf("unknown command %q, run worktrail --help", name)
		}
		f.StringVar(&jsonInput, "json", "", "Arguments as a JSON object, or - for stdin")
		for _, opt := range spec.options {
			f.String(opt.flag, "", opt.key)
		}
		if spec.event {
			f.String("id", "", "Existing client event ULID for an exact retry")
		}
	}
	if err := f.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}

	if name != "init" {
		if err := applyBoundTarget(&p, f, env); err != nil {
			return err
		}
	}
	var err error
	p.Server, err = serverURL(p.Server)
	if err != nil {
		return err
	}
	if !workspaceSlug.MatchString(p.Workspace) {
		return errors.New("workspace must be a lowercase slug up to 64 characters")
	}
	var revokeID string
	if name == "agents" && agentAction == "revoke" {
		if f.NArg() != 1 || f.Arg(0) == "" || strings.ContainsAny(f.Arg(0), "/\\") || f.Arg(0) == "." || f.Arg(0) == ".." {
			return errors.New("agents revoke requires one valid agent ID")
		}
		revokeID = f.Arg(0)
	} else if !tool && f.NArg() != 0 {
		return fmt.Errorf("%s does not take positional arguments", name)
	}
	if name == "init" {
		p, hookBinary, err = projectHookOptions(f, p, hookBinary)
		if err != nil {
			return err
		}
		return setupProject(dir, harness, p, hooks, hookBinary, out)
	}
	if name == "login" && !device {
		return errors.New("login requires browser approval with a device code")
	}
	if name == "hook" && event == "session-start" && summary != "" {
		return errors.New("--summary is only available for session-end")
	}
	var arguments json.RawMessage
	var id string
	if tool {
		arguments, id, err = prepareArguments(f, spec, jsonInput, in)
		if err != nil {
			return err
		}
	}
	if p.DataDir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		p.DataDir = filepath.Join(base, "worktrail")
	}
	if profileName != "" {
		if !workspaceSlug.MatchString(profileName) {
			return errors.New("profile must be a lowercase name up to 64 characters")
		}
		p.DataDir = filepath.Join(p.DataDir, "profiles", profileName)
	}
	db, err := p.openDB(ctx)
	if err != nil {
		return fmt.Errorf("open local outbox: %w", err)
	}
	defer db.Close()
	c := &client{profile: p, db: db, http: httpClient, token: env("WORKTRAIL_TOKEN")}
	if name == "login" {
		return c.login(ctx, scope, agent, stderr)
	}
	t, err := c.credentials()
	if err != nil {
		return err
	}
	switch name {
	case "outbox":
		return c.listOutbox(ctx, t, out)
	case "agents":
		return c.manageAgents(ctx, t, revokeID, out)
	case "sync":
		result, syncErr := c.sync(ctx, t, "", stderr)
		if err := printJSON(out, result); err != nil {
			return err
		}
		if syncErr != nil {
			return syncErr
		}
		if result.Rejected > 0 {
			return errors.New("some events were rejected, inspect worktrail outbox")
		}
		return nil
	case "hook":
		return c.hook(ctx, t, harness, event, summary, in, out, stderr)
	}

	if spec.event {
		return c.submit(ctx, t, operation{ID: id, Tool: name, Arguments: arguments}, out, stderr)
	}
	_, syncErr := c.sync(ctx, t, "", stderr)
	if syncErr != nil {
		fmt.Fprintf(stderr, "Pending events remain: %v\n", syncErr)
	}
	response, err := c.readTool(ctx, t, name, arguments)
	if err != nil {
		return err
	}
	return printJSON(out, response)
}

func readBounded(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxInputBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxInputBytes {
		return nil, errors.New("input is too large")
	}
	return data, nil
}

func prepareArguments(f *flag.FlagSet, spec command, input string, in io.Reader) (json.RawMessage, string, error) {
	values := make(map[string]any)
	if input != "" {
		data := []byte(input)
		if input == "-" {
			var err error
			data, err = readBounded(in)
			if err != nil {
				return nil, "", err
			}
		}
		if len(data) > maxInputBytes || !json.Valid(data) {
			return nil, "", errors.New("--json must contain a valid JSON object")
		}
		decoder := json.NewDecoder(strings.NewReader(string(data)))
		decoder.UseNumber()
		if err := decoder.Decode(&values); err != nil || values == nil {
			return nil, "", errors.New("--json must contain a valid JSON object")
		}
	}

	opts := append([]option(nil), spec.options...)
	if spec.event {
		opts = append(opts, option{"id", "id", ""})
	}
	explicit := make(map[string]string)
	f.Visit(func(set *flag.Flag) { explicit[set.Name] = set.Value.String() })
	if f.NArg() > 0 {
		if f.NArg() != 1 || spec.positional == "" {
			return nil, "", errors.New("unexpected positional arguments, run command --help")
		}
		for _, opt := range opts {
			if opt.key == spec.positional {
				if _, set := explicit[opt.flag]; set {
					return nil, "", fmt.Errorf("%s was supplied twice", opt.key)
				}
				explicit[opt.flag] = f.Arg(0)
				break
			}
		}
	}
	for _, opt := range opts {
		raw, exists := explicit[opt.flag]
		if !exists {
			continue
		}
		if _, exists := values[opt.key]; exists {
			return nil, "", fmt.Errorf("%s was supplied twice", opt.key)
		}
		switch opt.kind {
		case "int":
			n, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				return nil, "", fmt.Errorf("--%s expects an integer", opt.flag)
			}
			values[opt.key] = n
		case "json":
			if !json.Valid([]byte(raw)) {
				return nil, "", fmt.Errorf("--%s expects JSON", opt.flag)
			}
			values[opt.key] = json.RawMessage(raw)
		default:
			values[opt.key] = raw
		}
	}
	for _, key := range spec.required {
		v, ok := values[key]
		if !ok || v == nil || v == "" {
			return nil, "", fmt.Errorf("%s is required", key)
		}
	}
	var id string
	if spec.event {
		if v, present := values["id"]; present {
			var ok bool
			id, ok = v.(string)
			if !ok {
				return nil, "", errors.New("id must be a ULID string")
			}
			parsed, err := ulid.ParseStrict(id)
			if err != nil || parsed.String() != id {
				return nil, "", errors.New("id must be a canonical ULID")
			}
		} else {
			id = ulid.Make().String()
			values["id"] = id
		}
	}
	data, err := json.Marshal(values)
	if err != nil {
		return nil, "", err
	}
	if len(data) > maxInputBytes {
		return nil, "", errors.New("input is too large")
	}
	return data, id, nil
}

func printJSON(out io.Writer, payload any) error {
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(payload)
}
