package transport

import (
	_ "embed"
	"net/http"
)

//go:embed board.html
var boardHTML string

//go:embed board.js
var boardJS string

//go:embed board.css
var boardCSS string

func (s *server) board(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	boardAsset(w, r, "text/html; charset=utf-8", boardHTML)
}

func (s *server) boardScript(w http.ResponseWriter, r *http.Request) {
	boardAsset(w, r, "text/javascript; charset=utf-8", boardJS)
}

func (s *server) boardStyle(w http.ResponseWriter, r *http.Request) {
	boardAsset(w, r, "text/css; charset=utf-8", boardCSS)
}

func boardAsset(w http.ResponseWriter, r *http.Request, contentType, content string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(content))
	}
}
