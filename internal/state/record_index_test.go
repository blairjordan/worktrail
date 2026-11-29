package state

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestIndexedRecordSelectionSQLite(t *testing.T) {
	s, _ := newSQLite(t)
	exerciseIndexedRecordSelection(t, s, "team")
}

func TestIndexedRecordSelectionPostgres(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN is unset")
	}
	exerciseIndexedRecordSelection(t, openTestStore(t, "postgres", dsn), fmt.Sprintf("worktrail-records-%d", time.Now().UnixNano()))
}

func exerciseIndexedRecordSelection(t *testing.T, s *Store, workspace string) {
	t.Helper()
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	create := func(id, sender, recipient string, expires int) {
		call(t, s, workspace, sender, "handoff", map[string]any{
			"handoff_id": id, "title": id, "context_md": "Review this topic", "to_agent": recipient, "expires_in_seconds": expires,
		})
	}
	respond := func(id, status string) {
		call(t, s, workspace, "reader", "handoff_respond", map[string]any{"handoff_id": id, "status": status})
	}
	create("accepted", "other", "reader", 1)
	respond("accepted", "accepted")
	create("expired", "permitted", "reader", 1)
	create("broadcast", "permitted", "any", 99)
	create("targeted", "permitted", "reader", 99)
	create("denied-broadcast", "other", "any", 99)
	create("own-broadcast", "reader", "any", 99)
	create("for-someone-else", "permitted", "other", 99)
	create("declined", "permitted", "reader", 99)
	respond("declined", "declined")
	now = now.Add(time.Second)
	call(t, s, workspace, "reader", "handoff_allow", map[string]any{"senders": []string{"permitted", "reader"}})
	inbox := call(t, s, workspace, "reader", "inbox", nil).([]Record)
	if got := recordIDs(inbox); !reflect.DeepEqual(got, []string{"targeted", "broadcast", "accepted"}) {
		t.Fatalf("inbox did not preserve ordering, expiry, routing, and allow-list: %v", got)
	}
	brief := call(t, s, workspace, "reader", "brief", nil).(Brief)
	if got := recordIDs(brief.Handoffs); !reflect.DeepEqual(got, []string{"for-someone-else", "own-broadcast", "denied-broadcast", "targeted", "broadcast"}) {
		t.Fatalf("brief did not show waiting handoffs across the workspace: %v", got)
	}
	call(t, s, workspace, "reader", "handoff_allow", map[string]any{"senders": []string{}})
	inbox = call(t, s, workspace, "reader", "inbox", nil).([]Record)
	if got := recordIDs(inbox); !reflect.DeepEqual(got, []string{"accepted"}) {
		t.Fatalf("empty allow-list should preserve accepted handoffs: %v", got)
	}
	respond("accepted", "done")
	inbox = call(t, s, workspace, "reader", "inbox", nil).([]Record)
	if len(inbox) != 0 {
		t.Fatalf("completed handoff remained in inbox: %v", recordIDs(inbox))
	}
}

func TestRecordIndexBackfillFromExistingProjections(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "legacy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, migration := range migrations {
		if _, err := db.Exec(migration); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	future := now.Add(time.Hour)
	legacy := []Record{
		{Workspace: "b", Kind: "decision", ID: "previous", Status: "superseded", SourceSeq: 1},
		{Workspace: "b", Kind: "decision", ID: "current", Status: "accepted", SourceSeq: 2},
		{Workspace: "b", Kind: "task", ID: "pending", State: "open", SourceSeq: 3},
		{Workspace: "b", Kind: "handoff", ID: "incoming", Status: "waiting", ToAgent: "reader", FromAgent: "author", ExpiresAt: &future, SourceSeq: 4},
	}
	for i := 0; i < 110; i++ {
		legacy = append(legacy, Record{Workspace: "a", Kind: "task", ID: fmt.Sprintf("closed-%03d", i), State: "done", SourceSeq: int64(i + 1)})
	}
	for _, record := range legacy {
		document, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO qw_state_record (workspace, kind, id, seq, document) VALUES (?, ?, ?, ?, ?)`,
			record.Workspace, record.Kind, record.ID, record.SourceSeq, string(document)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		s, err := New(db, "sqlite")
		if err != nil {
			t.Fatal(err)
		}
		s.now = func() time.Time { return now }
		brief := call(t, s, "b", "reader", "brief", nil).(Brief)
		all := append(append(recordIDs(brief.Decisions), recordIDs(brief.Tasks)...), recordIDs(brief.Handoffs)...)
		if !reflect.DeepEqual(all, []string{"current", "pending", "incoming"}) {
			t.Fatalf("existing projections were not indexed: %v", all)
		}
		inbox := call(t, s, "b", "reader", "inbox", nil).([]Record)
		if got := recordIDs(inbox); !reflect.DeepEqual(got, []string{"incoming"}) {
			t.Fatalf("existing handoff was not indexed: %v", got)
		}
		closed := call(t, s, "a", "reader", "brief", nil).(Brief)
		if len(closed.Tasks) != 0 {
			t.Fatalf("closed projections leaked into brief: %v", recordIDs(closed.Tasks))
		}
	}
}

func recordIDs(records []Record) []string {
	ids := make([]string, 0, len(records))
	for _, record := range records {
		ids = append(ids, record.ID)
	}
	return ids
}
