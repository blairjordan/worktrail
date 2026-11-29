package state

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSQLiteAppendRollsBackLogProjectionAndIndex(t *testing.T) {
	s, _ := newSQLite(t)
	previous := call(t, s, "team", "author", "decide", map[string]any{
		"decision_id": "earlier", "title": "Existing approach", "rationale": "Preserve the baseline",
	}).(Event)
	wake, unsubscribe := s.Subscribe("team")
	defer unsubscribe()
	// The write reaches the log, FTS index, and both decision projections before
	// the AFTER trigger fails. RAISE(FAIL) leaves the rollback to the caller.
	if _, err := s.db.Exec(`CREATE TRIGGER inject_projection_failure AFTER INSERT ON qw_state_record
		WHEN NEW.kind = 'decision' AND NEW.id = 'replacement'
		BEGIN SELECT RAISE(FAIL, 'injected projection failure'); END`); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{
		"id": "01J9VY31X4A9Y4DG6D6T6YPCMF", "decision_id": "replacement", "supersedes": "earlier",
		"title": "Tentative replacement", "rationale": "Exercise atomic rollback",
	}
	err := checkStatus(t, s, "team", "author", "decide", args, 500)
	if err == nil || !strings.Contains(err.Error(), "injected projection failure") {
		t.Fatalf("write did not reach the injected failure: %v", err)
	}
	select {
	case <-wake:
		t.Fatal("rolled-back operation woke a subscriber")
	default:
	}
	page := call(t, s, "team", "reader", "events", nil).(EventPage)
	if page.Watermark != previous.Seq || len(page.Events) != 1 || page.Events[0].ID != previous.ID {
		t.Fatalf("rolled-back event reached the log: %#v", page)
	}
	prior := call(t, s, "team", "reader", "decision", map[string]any{"decision_id": "earlier"}).(Record)
	if prior.Status != "accepted" || prior.SupersededBy != "" || prior.SourceSeq != previous.Seq {
		t.Fatalf("supersession escaped rollback: %#v", prior)
	}
	checkStatus(t, s, "team", "reader", "decision", map[string]any{"decision_id": "replacement"}, 404)
	var indexed int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM qw_state_search WHERE qw_state_search MATCH ? AND seq = ?`, workspaceMatch("team"), previous.Seq+1).Scan(&indexed); err != nil || indexed != 0 {
		t.Fatalf("rolled-back FTS rows = %d, error = %v", indexed, err)
	}
	if _, err := s.db.Exec(`DROP TRIGGER inject_projection_failure`); err != nil {
		t.Fatal(err)
	}
	retried := call(t, s, "team", "author", "decide", args).(Event)
	if retried.Seq != previous.Seq+1 || retried.ID != args["id"] {
		t.Fatalf("retry did not reuse the next sequence and original identity: %#v", retried)
	}
	search := call(t, s, "team", "reader", "search", map[string]any{"query": "tentative rollback"}).(EventPage)
	if len(search.Events) != 1 || search.Events[0].ID != retried.ID {
		t.Fatalf("committed retry missing from the FTS index: %#v", search)
	}
	select {
	case <-wake:
	default:
		t.Fatal("commit did not wake the subscriber")
	}
}

func TestSQLiteRedactionRollsBackIndexRemovalAndEventChanges(t *testing.T) {
	s, _ := newSQLite(t)
	decision := call(t, s, "team", "author", "decide", map[string]any{
		"title": "Searchable evidence", "rationale": "Preserve original text if redaction fails",
	}).(Event)
	if _, err := s.db.Exec(`CREATE TRIGGER inject_replay_failure AFTER DELETE ON qw_state_record
		BEGIN SELECT RAISE(FAIL, 'injected replay failure'); END`); err != nil {
		t.Fatal(err)
	}
	err := checkStatus(t, s, "team", "owner", "redact", map[string]any{"event_id": decision.ID}, 500)
	if err == nil || !strings.Contains(err.Error(), "injected replay failure") {
		t.Fatalf("redaction did not reach the injected failure: %v", err)
	}
	page := call(t, s, "team", "reader", "events", nil).(EventPage)
	if len(page.Events) != 1 || !reflect.DeepEqual(page.Events[0], decision) {
		t.Fatalf("redaction escaped rollback: %#v", page)
	}
	search := call(t, s, "team", "reader", "search", map[string]any{"query": "searchable evidence"}).(EventPage)
	if len(search.Events) != 1 || search.Events[0].ID != decision.ID {
		t.Fatalf("failed redaction removed FTS contents: %#v", search)
	}
	projected := call(t, s, "team", "reader", "decision", map[string]any{"decision_id": decision.SubjectID}).(Record)
	if projected.Title != "Searchable evidence" || projected.RedactedAt != nil {
		t.Fatalf("failed redaction changed the projection: %#v", projected)
	}
}

func TestSQLiteBackupRestoresCursorsSearchAndReplay(t *testing.T) {
	s, _ := newSQLite(t)
	decisionArgs := map[string]any{
		"id": "01J9VY31X4A9Y4DG6D6T6YPCMF", "decision_id": "restore-plan",
		"title": "Archive rotation", "rationale": "Test the online SQLite backup",
	}
	original := call(t, s, "team", "author", "decide", decisionArgs).(Event)
	call(t, s, "team", "author", "note", map[string]any{"body_md": "Archive dry run complete"})
	call(t, s, "team", "author", "task_update", map[string]any{"title": "Check the restore", "task_id": "check"})
	call(t, s, "team", "alice", "brief", map[string]any{"limit": 2})
	call(t, s, "team", "alice", "ack", map[string]any{"seq": 1})
	call(t, s, "team", "bob", "brief", nil)
	call(t, s, "team", "bob", "ack", map[string]any{"seq": 2})
	backup := filepath.Join(t.TempDir(), "point in time.sqlite")
	if _, err := s.db.Exec(`VACUUM INTO ?`, backup); err != nil {
		t.Fatalf("SQLite backup failed: %v", err)
	}
	call(t, s, "team", "author", "note", map[string]any{"body_md": "Only the source sees this later write"})

	restored := openTestStore(t, "sqlite", backup)
	latest, err := restored.LatestSequence(context.Background(), "team")
	if err != nil || latest != 3 {
		t.Fatalf("restore sequence = %d, error = %v", latest, err)
	}
	checkStatus(t, restored, "team", "alice", "ack", map[string]any{"seq": 3}, 409)
	for agent, expected := range map[string]int64{"alice": 1, "bob": 2} {
		ack := call(t, restored, "team", agent, "ack", map[string]any{"seq": 0}).(map[string]int64)
		if ack["last_ack_seq"] != expected {
			t.Fatalf("%s restored acknowledgment = %d, want %d", agent, ack["last_ack_seq"], expected)
		}
	}
	call(t, restored, "team", "bob", "ack", map[string]any{"seq": 3})
	brief := call(t, restored, "team", "alice", "brief", nil).(Brief)
	if brief.LastAckSeq != 1 || len(brief.Events) != 2 || brief.Events[0].Seq != 2 || len(brief.Tasks) != 1 || brief.Tasks[0].ID != "check" {
		t.Fatalf("restored brief did not resume with its original projection: %#v", brief)
	}
	search := call(t, restored, "team", "alice", "search", map[string]any{"query": "archive rotation"}).(EventPage)
	if len(search.Events) != 1 || search.Events[0].ID != original.ID {
		t.Fatalf("restored FTS content missing: %#v", search)
	}
	duplicate := call(t, restored, "team", "author", "decide", decisionArgs).(Event)
	if !reflect.DeepEqual(duplicate, original) {
		t.Fatalf("restored replay returned %#v, want %#v", duplicate, original)
	}
	decisionArgs["title"] = "Conflicting replay"
	checkStatus(t, restored, "team", "author", "decide", decisionArgs, 409)
	fresh := call(t, restored, "team", "author", "note", map[string]any{"body_md": "Write after restore"}).(Event)
	if fresh.Seq != 4 {
		t.Fatalf("first new sequence after restore = %d, want 4", fresh.Seq)
	}
}

func TestSQLiteRedactingStandaloneContentPreservesExistingProjection(t *testing.T) {
	s, _ := newSQLite(t)
	decision := call(t, s, "team", "author", "decide", map[string]any{
		"title": "Existing decision", "rationale": "Keep projection unchanged",
	}).(Event)
	before := call(t, s, "team", "reader", "decision", map[string]any{"decision_id": decision.SubjectID}).(Record)
	note := call(t, s, "team", "author", "note", map[string]any{"body_md": "Remove the scratch text"}).(Event)
	if _, err := s.db.Exec(`CREATE TRIGGER forbid_projection_replay BEFORE DELETE ON qw_state_record
		BEGIN SELECT RAISE(FAIL, 'standalone content should not rebuild projections'); END`); err != nil {
		t.Fatal(err)
	}
	redaction := call(t, s, "team", "owner", "redact", map[string]any{"event_id": note.ID}).(Event)
	page := call(t, s, "team", "reader", "events", map[string]any{"after": decision.Seq}).(EventPage)
	if len(page.Events) != 2 || page.Events[0].RedactedAt == nil || page.Events[0].BodyMD != "" || page.Events[1].ID != redaction.ID {
		t.Fatalf("standalone redaction did not update the committed log: %#v", page)
	}
	search := call(t, s, "team", "reader", "search", map[string]any{"query": "scratch text"}).(EventPage)
	if len(search.Events) != 0 {
		t.Fatalf("standalone redaction left searchable content: %#v", search)
	}
	after := call(t, s, "team", "reader", "decision", map[string]any{"decision_id": decision.SubjectID}).(Record)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("standalone redaction changed the existing projection: %#v -> %#v", before, after)
	}
}
