package state

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSQLiteKeywordSearch(t *testing.T) {
	s, _ := newSQLite(t)
	exerciseKeywordSearch(t, s, "Team.alpha", "team:alpha")
}

func TestPostgresKeywordSearch(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN is unset")
	}
	prefix := fmt.Sprintf("worktrail-search-%d", time.Now().UnixNano())
	exerciseKeywordSearch(t, openTestStore(t, "postgres", dsn), prefix+"-one", prefix+"-two")
}

func exerciseKeywordSearch(t *testing.T, s *Store, first, second string) {
	t.Helper()
	decision := call(t, s, first, "author", "decide", map[string]any{
		"decision_id": "---", "title": "Snapshot staging", "rationale": "Keep archive rotation predictable",
	}).(Event)
	note := call(t, s, first, "author", "note", map[string]any{"body_md": "Archive this regularly"}).(Event)
	call(t, s, second, "author", "note", map[string]any{"body_md": "Snapshot archive rotation"})
	find := func(workspace, query string) EventPage {
		return call(t, s, workspace, "reader", "search", map[string]any{"query": query}).(EventPage)
	}
	if results := find(first, `ARCH rotation SNAP`); len(results.Events) != 1 || results.Events[0].ID != decision.ID {
		t.Fatalf("search did not combine title, rationale, and prefixes: %#v", results)
	}
	if results := find(first, `snapshot OR regularly`); len(results.Events) != 0 {
		t.Fatalf("search interpreted keywords as query operators: %#v", results)
	}
	if results := find(first, `***`); len(results.Events) != 0 {
		t.Fatalf("punctuation-only query produced results: %#v", results)
	}
	call(t, s, first, "owner", "redact", map[string]any{"event_id": decision.ID})
	if results := find(first, "snapshot"); len(results.Events) != 0 {
		t.Fatalf("redacted title remained searchable: %#v", results)
	}
	if results := find(first, "archive"); len(results.Events) != 1 || results.Events[0].ID != note.ID {
		t.Fatalf("redaction affected an unrelated event: %#v", results)
	}
	if results := find(second, "archive snapshot"); len(results.Events) != 1 || results.Events[0].Workspace != second {
		t.Fatalf("redaction and search failed to isolate the second workspace: %#v", results)
	}
	var rows int
	if s.dialect == "sqlite" {
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM qw_state_search WHERE qw_state_search MATCH ? AND seq = ?`, workspaceMatch(first), decision.Seq).Scan(&rows); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM qw_state_search WHERE workspace = $1 AND seq = $2`, first, decision.Seq).Scan(&rows); err != nil {
			t.Fatal(err)
		}
	}
	if rows != 0 {
		t.Fatal("redaction left an index entry for the redacted event")
	}
}

func TestKeywordSearchBackfillsOnceAcrossWorkspaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, statement := range migrations {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	for _, workspace := range []string{"a", "b"} {
		for seq := int64(1); seq <= 102; seq++ {
			body, redacted := "Legacy snapshot", any(nil)
			if seq == 1 {
				body, redacted = "Legacy hidden content", int64(1)
			}
			if _, err := db.Exec(`INSERT INTO qw_state_event (`+eventColumns+`, fingerprint) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				seq, fmt.Sprint(seq), workspace, "legacy", "note", "subject", body, `{}`, 1, redacted, "fingerprint"); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := 0; i < 2; i++ {
		s, err := New(db, "sqlite")
		if err != nil {
			t.Fatal(err)
		}
		for _, workspace := range []string{"a", "b"} {
			page := call(t, s, workspace, "reader", "search", map[string]any{"query": "legacy snapshot", "limit": 100}).(EventPage)
			if len(page.Events) != 100 || !page.HasMore || page.Events[0].Seq != 2 || page.Events[99].Seq != 101 {
				t.Fatalf("unexpected backfill for workspace %s: count %d, watermark %d, more %t", workspace, len(page.Events), page.Watermark, page.HasMore)
			}
		}
		var indexed int
		if err := db.QueryRow(`SELECT COUNT(*) FROM qw_state_search`).Scan(&indexed); err != nil || indexed != 202 {
			t.Fatalf("expected 202 index entries, got %d, %v", indexed, err)
		}
	}
}
