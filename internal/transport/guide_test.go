package transport

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientGuideUsesConfiguredOrigin(t *testing.T) {
	mux := http.NewServeMux()
	register(mux, nil, nil, "https://trail.example")
	for _, tc := range []struct {
		query, contains string
		status          int
	}{
		{"", "connect to your workspace", 200},
		{"?workspace=my-project", "https://trail.example/mcp?workspace=my-project", 200},
		{"?workspace=%3Cscript%3E", "invalid workspace", 400},
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "http://untrusted.example/guide/agents"+tc.query, nil))
		body := w.Body.String()
		if w.Code != tc.status || !strings.Contains(body, tc.contains) || strings.Contains(body, "untrusted.example") {
			t.Fatalf("guide %q returned %d or unexpected origin/content", tc.query, w.Code)
		}
	}
}
