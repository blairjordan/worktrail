package state

import (
	"strings"
	"testing"
)

func TestProgressHeadline(t *testing.T) {
	s, _ := newSQLite(t)
	labelled := call(t, s, "team", "worker", "report_progress", map[string]any{
		"body_md": "Token expiry compared with < instead of <=. Fix is in review.", "headline": " Fixing auth token expiry ",
	}).(Event)
	if labelled.Kind != "note" || labelled.Data["headline"] != "Fixing auth token expiry" {
		t.Fatalf("headline was not stored trimmed on the note: %#v", labelled)
	}
	plain := call(t, s, "team", "worker", "note", map[string]any{"body_md": "No label."}).(Event)
	if _, present := plain.Data["headline"]; present {
		t.Fatalf("a note without a headline gained one: %#v", plain.Data)
	}
	for _, headline := range []any{strings.Repeat("a", maxHeadlineRunes+1), "two\nlines", "   ", 7} {
		checkStatus(t, s, "team", "worker", "report_progress", map[string]any{"body_md": "Body.", "headline": headline}, 400)
	}
	call(t, s, "team", "worker", "note", map[string]any{"body_md": "Body.", "headline": strings.Repeat("é", maxHeadlineRunes)})
	checkStatus(t, s, "team", "worker", "message", map[string]any{"body_md": "Body.", "headline": "Not for messages"}, 400)

	call(t, s, "team", "administrator", "redact", map[string]any{"event_id": labelled.ID})
	page := call(t, s, "team", "reader", "events", map[string]any{"after": labelled.Seq - 1, "limit": 1}).(EventPage)
	if len(page.Events) != 1 || page.Events[0].RedactedAt == nil || len(page.Events[0].Data) != 0 {
		t.Fatalf("redaction kept the headline: %#v", page.Events)
	}
}
