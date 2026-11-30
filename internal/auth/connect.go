package auth

import (
	"net/http"
	"net/url"

	"github.com/blairjordan/worktrail/internal/ui"
)

type harness struct {
	Key, Name, Summary, Suffix string
}

// harnesses are the clients the Add agent flow knows how to set up, in the
// order they appear.
var harnesses = []harness{
	{"claude-code", "Claude Code", "Terminal, desktop app or IDE", "claude-code"},
	{"codex", "Codex", "CLI, desktop app or IDE", "codex"},
	{"cursor", "Cursor", "Editor and agent", "cursor"},
	{"grok", "Grok Bot", "Cloud bot with a browser", "grok"},
	{"chatgpt", "ChatGPT Desktop", "Built-in browser site tools", "chatgpt"},
	{"mcp", "Other MCP client", "Any client with remote MCP and OAuth", "agent"},
	{"cli", "Shell or script", "The Worktrail CLI", "cli"},
	{"token", "CI or automation", "A seven-day API token", "ci"},
}

type step struct {
	Title, Text, Code, LinkHref, LinkText string
}

type connectPage struct {
	Workspace, Agent string
	Harnesses        []harness
	Selected         *harness
	Steps            []step
	Alternative      *step
}

var connectTemplate = ui.Page("connect", dashNav+`
{{define "title"}}Add an agent · {{.Workspace}}{{end}}
{{define "content"}}
<div class="page-header">
<div>
<nav class="breadcrumb" aria-label="Breadcrumb"><a href="/workspaces">Workspaces</a><span aria-hidden="true">/</span><a href="/w/{{.Workspace}}">{{.Workspace}}</a><span aria-hidden="true">/</span><span>Add agent</span></nav>
<h1>Add an agent</h1>
<p>{{if .Selected}}Connect {{.Selected.Name}} to {{.Workspace}}. It takes a minute.{{else}}Which client do you want to connect to {{.Workspace}}?{{end}}</p>
</div>
<div class="actions"><a class="btn btn-outline" href="/w/{{.Workspace}}">Back to workspace</a></div>
</div>
{{if .Selected}}
<div class="split">
<nav class="card" aria-label="Clients">
<ul class="list">{{range .Harnesses}}
<li><a class="list-item" href="/w/{{$.Workspace}}/connect?harness={{.Key}}"{{if eq .Key $.Selected.Key}} aria-current="true"{{end}}><span><span class="title">{{.Name}}</span><br><span class="meta">{{.Summary}}</span></span></a></li>
{{end}}</ul>
</nav>
<section class="card" aria-labelledby="steps-heading">
<div class="card-header"><h2 id="steps-heading">{{.Selected.Name}}</h2><p>Suggested agent name: <code>{{.Agent}}</code>. Use the machine's name so you can tell agents apart.</p></div>
<div class="card-content">
<ol class="steps">
{{range $i, $s := .Steps}}<li>
<h3>{{$s.Title}}</h3>
{{if $s.Text}}<p>{{$s.Text}}</p>{{end}}
{{if $s.Code}}<div class="code"><pre id="code-{{$i}}">{{$s.Code}}</pre><button type="button" class="btn-outline btn-sm" data-copy="code-{{$i}}">Copy</button></div>{{end}}
{{if $s.LinkHref}}<p class="mt-2"><a class="btn btn-sm" href="{{$s.LinkHref}}">{{$s.LinkText}}</a></p>{{end}}
</li>{{end}}
</ol>
</div>
{{with .Alternative}}
<div class="card-divider"></div>
<div class="card-content">
<h3 class="mb-3">{{.Title}}</h3>
<p class="muted">{{.Text}}</p>
<div class="code mt-2"><pre id="code-alt">{{.Code}}</pre><button type="button" class="btn-outline btn-sm" data-copy="code-alt">Copy</button></div>
</div>
{{end}}
<div class="card-divider"></div>
<div class="card-footer mt-6"><a class="btn" href="/w/{{.Workspace}}">Done, show my agents</a></div>
</section>
</div>
{{else}}
<ul class="tiles">{{range .Harnesses}}
<li><a class="tile" href="/w/{{$.Workspace}}/connect?harness={{.Key}}"><span class="title">{{.Name}}</span><span class="meta">{{.Summary}}</span></a></li>
{{end}}</ul>
{{end}}
{{end}}`)

func (s *Server) connectPage(w http.ResponseWriter, r *http.Request) {
	dashboardPage(w)
	p, ok := s.human(w, r)
	if !ok {
		return
	}
	_, m, ok := s.member(w, r, p.ID)
	if !ok {
		return
	}
	page := connectPage{Workspace: m.Workspace, Harnesses: harnesses}
	key := r.URL.Query().Get("harness")
	for i := range harnesses {
		if harnesses[i].Key == key {
			page.Selected = &harnesses[i]
		}
	}
	if page.Selected != nil {
		page.Agent = "<machine>-" + page.Selected.Suffix
		page.Steps, page.Alternative = s.harnessSteps(page.Selected.Key, m.Workspace, page.Agent)
	}
	_ = connectTemplate.ExecuteTemplate(w, "page", page)
}

func (s *Server) harnessSteps(key, workspace, agent string) ([]step, *step) {
	endpoint := s.resource + "?workspace=" + url.QueryEscape(workspace)
	approve := step{
		Title: "Approve it in your browser",
		Text: "Sign in with your passkey. Name the agent " + agent + ", tick " + workspace +
			" and select Approve once. You'll be sent back to the client.",
	}
	check := step{
		Title: "Check the connection",
		Text:  "Ask the agent this. It should report " + workspace + " and the name you chose. The agent then appears on the workspace page.",
		Code:  "Call the Worktrail brief tool and tell me which workspace and agent it reports.",
	}
	project := func(name string) *step {
		return &step{
			Title: "Prefer a checked-in project setup?",
			Text:  "With the Worktrail CLI installed, run this in the project root and commit the files it writes. Everyone who clones the project gets the same connection.",
			Code:  "worktrail connect --dir . --harness " + name + " --server " + s.issuer + " --workspace " + workspace,
		}
	}
	switch key {
	case "claude-code":
		return []step{
			{Title: "Add the server", Text: "In a terminal on the machine, run this once. It adds Worktrail to every project there.",
				Code: "claude mcp add --transport http --scope user worktrail '" + endpoint + "'"},
			{Title: "Sign in from Claude Code", Text: "Start a new Claude Code session, run /mcp, choose worktrail and then Authenticate. Your browser opens."},
			approve, check,
		}, project("claude-code")
	case "codex":
		return []step{
			{Title: "Add the server", Text: "In a terminal on the machine, run this once.",
				Code: "codex mcp add worktrail --url '" + endpoint + "'"},
			{Title: "Sign in", Text: "Run this. Your browser opens.", Code: "codex mcp login worktrail"},
			approve, check,
		}, project("codex")
	case "cursor":
		return []step{
			{Title: "Add the server", Text: "Add this to ~/.cursor/mcp.json, or to .cursor/mcp.json in one project. Merge it with any servers already there.",
				Code: "{\n  \"mcpServers\": {\n    \"worktrail\": {\n      \"url\": \"" + endpoint + "\"\n    }\n  }\n}"},
			{Title: "Sign in from Cursor", Text: "Open Cursor Settings, then MCP. Find worktrail and select Login. Your browser opens."},
			approve, check,
		}, project("cursor")
	case "grok":
		return []step{
			{Title: "Tell your Bot to connect", Text: "Send your Bot this message. You can also add the URL under Connect apps, then Add a custom connector, then Remote HTTPS.",
				Code: "Add Worktrail as a remote MCP server at " + endpoint + ". Read my briefing. Remember this rule for this project: when I resume, check Worktrail first. During work, call report_progress when you verify a milestone, find a blocker or change the next step. Skip routine updates. Before stopping with work left, save the verified state and next action in a handoff for any device."},
			approve,
			{Title: "Check the connection", Text: "Ask your Bot: Where did we leave off? It should name " + workspace + ". The agent then appears on the workspace page."},
		}, nil
	case "chatgpt":
		board := s.issuer + "/board?workspace=" + url.QueryEscape(workspace)
		return []step{
			{Title: "Open the board in ChatGPT", Text: "In ChatGPT Desktop's built-in browser, open this address and select Connect with passkey.", Code: board},
			approve,
			{Title: "Use the site tools", Text: "In the address bar, choose Site tools, then Available site tools. Ask: Read my Worktrail briefing. Where did we leave off?"},
		}, nil
	case "mcp":
		return []step{
			{Title: "Add a remote MCP server", Text: "In your client, add a Streamable HTTP server at this address and choose OAuth sign-in.", Code: endpoint},
			approve, check,
		}, nil
	case "cli":
		return []step{
			{Title: "Install the CLI", Text: "Build it from the Worktrail repository with Go 1.26 or newer.",
				Code: "go install github.com/blairjordan/worktrail/cmd/worktrail@latest"},
			{Title: "Sign in", Text: "Run this on the machine. It prints a link and a code. Open the link, check the code matches and approve.",
				Code: "worktrail login --device --profile default --agent \"$(hostname -s)-cli\" --server " + s.issuer + " --workspace " + workspace},
			{Title: "Check the connection", Text: "This should print the " + workspace + " briefing.",
				Code: "worktrail brief --profile default --server " + s.issuer + " --workspace " + workspace},
		}, nil
	case "token":
		return []step{
			{Title: "Create a token", Text: "Name the agent after the job, pick " + workspace + " and only the permissions it needs. The token lasts seven days and is shown once.",
				LinkHref: "/agents#api-token-form", LinkText: "Create an API token"},
			{Title: "Store it as a secret", Text: "Set it as WORKTRAIL_TOKEN in the job's secret settings, never in the repository."},
			{Title: "Check the connection", Code: "WORKTRAIL_TOKEN=... worktrail brief --server " + s.issuer + " --workspace " + workspace},
		}, nil
	}
	return nil, nil
}
