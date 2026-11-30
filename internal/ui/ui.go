// Package ui holds the shared look of Worktrail's browser pages: one
// stylesheet, one small script and a base layout that page templates fill in.
package ui

import (
	_ "embed"
	"fmt"
	"html/template"
	"net/http"
	"strings"
	"time"
)

var (
	//go:embed ui.css
	stylesheet string
	//go:embed ui.js
	script string
)

// Funcs are available to every page template.
var Funcs = template.FuncMap{
	"ago":     Ago,
	"initial": Initial,
	"utc":     func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") },
}

// Initial is the first letter of a name, upper-cased, for avatars.
func Initial(name string) string {
	for _, r := range name {
		return strings.ToUpper(string(r))
	}
	return "?"
}

// The base layout. A page defines "title" and "content", and may define
// "head" for extra head elements and "nav" for links on the right of the bar.
const base = `{{define "page"}}<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{template "title" .}} · Worktrail</title>
<link rel="stylesheet" href="/ui.css">
<script src="/ui.js" defer></script>
{{block "head" .}}{{end}}
</head>
<body>
<header class="topbar"><div class="container topbar-inner">
<a class="brand" href="/"><span class="brand-mark" aria-hidden="true"></span>Worktrail</a>
<nav class="topnav" aria-label="Main">{{block "nav" .}}{{end}}</nav>
</div></header>
<main class="container {{block "layout" .}}{{end}}">
{{template "content" .}}
</main>
</body>
</html>{{end}}`

var layout = template.Must(template.New("base").Funcs(Funcs).Parse(base))

// Page parses a page template on top of the base layout. Render it with
// ExecuteTemplate(w, "page", data).
func Page(name, src string) *template.Template {
	return template.Must(template.Must(layout.Clone()).New(name).Parse(src))
}

// Ago describes how long ago t was, for example "3 minutes ago".
func Ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return plural(int(d/time.Minute), "minute")
	case d < 24*time.Hour:
		return plural(int(d/time.Hour), "hour")
	case d < 30*24*time.Hour:
		return plural(int(d/(24*time.Hour)), "day")
	}
	return t.UTC().Format("2 Jan 2006")
}

func plural(n int, unit string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s ago", unit)
	}
	return fmt.Sprintf("%d %ss ago", n, unit)
}

// Register serves the shared stylesheet and script.
func Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /ui.css", asset("text/css; charset=utf-8", stylesheet))
	mux.HandleFunc("GET /ui.js", asset("text/javascript; charset=utf-8", script))
}

func asset(contentType, content string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(content))
		}
	}
}
