package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/lib/pq"
	_ "modernc.org/sqlite"
)

func newSQLite(t testing.TB) (*Store, func() *Store) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.sqlite")
	open := func() *Store {
		t.Helper()
		dsn := url.URL{Scheme: "file", Path: path}
		query := dsn.Query()
		query.Add("_pragma", "busy_timeout(5000)")
		query.Add("_pragma", "journal_mode(WAL)")
		dsn.RawQuery = query.Encode()
		return openTestStore(t, "sqlite", dsn.String())
	}
	return open(), open
}

func openTestStore(t testing.TB, dialect, dsn string) *Store {
	t.Helper()
	db, err := sql.Open(dialect, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store, err := New(db, dialect)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func call(t testing.TB, s *Store, workspace, agent, tool string, args map[string]any) any {
	t.Helper()
	result, err := s.Call(context.Background(), workspace, agent, tool, args)
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	return result
}

func checkStatus(t *testing.T, s *Store, workspace, agent, tool string, args map[string]any, expected int) error {
	t.Helper()
	_, err := s.Call(context.Background(), workspace, agent, tool, args)
	if status := Status(err); status != expected {
		t.Fatalf("%s returned status %d, want %d (%v)", tool, status, expected, err)
	}
	return err
}

func TestReplayAfterReopenAndWorkspaceIsolation(t *testing.T) {
	s, reopen := newSQLite(t)
	replayAndIsolation(t, s, reopen, "one", "two")
}

func TestPostgresReplayAndWorkspaceIsolation(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN is unset")
	}
	reopen := func() *Store { return openTestStore(t, "postgres", dsn) }
	prefix := fmt.Sprintf("worktrail-test-%d", time.Now().UnixNano())
	replayAndIsolation(t, reopen(), reopen, prefix+"-one", prefix+"-two")
}

func replayAndIsolation(t *testing.T, s *Store, reopen func() *Store, first, second string) {
	t.Helper()
	const eventID = "01J9VY31X4A9Y4DG6D6T6YPCMF"
	args := map[string]any{"id": eventID, "title": "Record the decision", "rationale": "Keep payloads local", "decision_id": "isolated"}
	original := call(t, s, first, "author", "decide", args).(Event)
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	s = reopen()
	duplicate := call(t, s, first, "author", "decide", args).(Event)
	if !reflect.DeepEqual(original, duplicate) {
		t.Fatalf("duplicate differs after reopening: %#v != %#v", original, duplicate)
	}
	checkStatus(t, s, first, "another", "decide", args, 409)
	args["rationale"] = "Different content"
	checkStatus(t, s, first, "author", "decide", args, 409)
	checkStatus(t, s, second, "author", "decision", map[string]any{"decision_id": "isolated"}, 404)
	other := call(t, s, second, "another", "decide", args).(Event)
	if original.Seq != 1 || other.Seq != 1 {
		t.Fatalf("workspace sequences are not independent: %d %d", original.Seq, other.Seq)
	}
	page := call(t, s, first, "author", "events", nil).(EventPage)
	if len(page.Events) != 1 || page.Events[0].BodyMD != "Keep payloads local" {
		t.Fatalf("unexpected event page: %#v", page)
	}
}

func TestConcurrentClaimsAndLeaseExpiry(t *testing.T) {
	s, reopen := newSQLite(t)
	other := reopen()
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	s.now, other.now = func() time.Time { return now }, func() time.Time { return now }
	created := call(t, s, "team", "author", "task_update", map[string]any{"task_id": "test", "title": "A task"}).(Event)
	if integer(created.Data, "version", 0) != 1 {
		t.Fatalf("unexpected task creation version: %#v", created.Data)
	}
	type result struct {
		event Event
		err   error
		agent string
	}
	claims := make(chan result, 2)
	ready := make(chan struct{})
	var wg sync.WaitGroup
	for index, store := range []*Store{s, other} {
		agent := fmt.Sprintf("agent-%d", index)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-ready
			output, err := store.Call(context.Background(), "team", agent, "task_claim", map[string]any{"task_id": "test", "version": json.Number("1"), "lease_seconds": 10})
			event, _ := output.(Event)
			claims <- result{event, err, agent}
		}()
	}
	close(ready)
	wg.Wait()
	close(claims)
	var winner, loser result
	for claim := range claims {
		if claim.err == nil {
			winner = claim
		} else {
			loser = claim
		}
	}
	var conflict *Error
	if winner.agent == "" || !errors.As(loser.err, &conflict) || conflict.StatusCode != 409 || conflict.Current == nil || conflict.Current.OwnerAgent != winner.agent {
		t.Fatalf("unexpected claims: winning %#v, losing %#v", winner, loser)
	}
	blocked := checkStatus(t, s, "team", loser.agent, "task_claim", map[string]any{"task_id": "test", "version": 2}, 409)
	if !errors.As(blocked, &conflict) || conflict.Current.OwnerAgent != winner.agent {
		t.Fatalf("lease conflict omits current task: %v", blocked)
	}
	now = now.Add(10 * time.Second)
	checkStatus(t, s, "team", winner.agent, "task_update", map[string]any{"task_id": "test", "version": 2, "state": "done"}, 409)
	claim := call(t, s, "team", loser.agent, "task_claim", map[string]any{"task_id": "test", "version": 2}).(Event)
	if claim.Seq != 3 || integer(claim.Data, "version", 0) != 3 || !milliseconds(claim.Data, "lease_until").Equal(now.Add(2*time.Hour)) {
		t.Fatalf("expiry claim has incorrect sequence/version/lease: %#v", claim)
	}
}

func TestBriefBudgetAckAndPostCommitWake(t *testing.T) {
	s, _ := newSQLite(t)
	wake, cancel := s.Subscribe("team")
	defer cancel()
	other, otherCancel := s.Subscribe("other")
	defer otherCancel()
	large := call(t, s, "team", "author", "note", map[string]any{"body_md": strings.Repeat("word ", 5000)}).(Event)
	select {
	case <-wake:
	default:
		t.Fatal("commit did not wake subscriber")
	}
	select {
	case <-other:
		t.Fatal("another workspace woke")
	default:
	}
	for i := 0; i < 3; i++ {
		call(t, s, "team", "author", "note", map[string]any{"body_md": fmt.Sprintf("Small note %d", i)})
	}
	brief := call(t, s, "team", "reader", "brief", map[string]any{"token_budget": 256, "limit": 1}).(Brief)
	if brief.Watermark != 1 || brief.LatestSeq != 4 || !brief.HasMore || len(brief.Events) != 1 || !brief.Events[0].Truncated || jsonSize(brief) > 1024 {
		t.Fatalf("incorrect bounded brief: %#v", brief)
	}
	checkStatus(t, s, "team", "reader", "ack", map[string]any{"seq": 2}, 409)
	checkStatus(t, s, "team", "other-agent", "ack", map[string]any{"seq": 1}, 409)
	checkStatus(t, s, "other", "reader", "ack", map[string]any{"seq": 1}, 409)
	call(t, s, "team", "reader", "ack", map[string]any{"seq": 1})
	call(t, s, "team", "reader", "ack", map[string]any{"seq": 0})
	brief = call(t, s, "team", "reader", "brief", nil).(Brief)
	if brief.Watermark != 4 || brief.LastAckSeq != 1 || len(brief.Events) != 3 || brief.Events[0].Seq != 2 {
		t.Fatalf("brief failed to resume at cursor: %#v", brief)
	}
	page := call(t, s, "team", "reader", "events", nil).(EventPage)
	if page.Events[0].BodyMD != large.BodyMD {
		t.Fatal("the full event could not be retrieved through events")
	}
}

func TestHandoffsRedactionAndSecrets(t *testing.T) {
	s, _ := newSQLite(t)
	call(t, s, "team", "recipient", "handoff_allow", map[string]any{"senders": []string{"author"}})
	args := map[string]any{"handoff_id": "next", "to_agent": "recipient", "title": "Outline", "context_md": "Context to be erased", "refs": []any{"branch-to-be-erased"}}
	checkStatus(t, s, "team", "outsider", "handoff", args, 403)
	handoff := call(t, s, "team", "author", "handoff", args).(Event)
	checkStatus(t, s, "team", "outsider", "handoff_respond", map[string]any{"handoff_id": "next", "status": "accepted"}, 403)
	inbox := call(t, s, "team", "recipient", "inbox", nil).([]Record)
	if len(inbox) != 1 || inbox[0].Agent != "author" || inbox[0].Workspace != "team" {
		t.Fatalf("missing attributed handoff: %#v", inbox)
	}
	call(t, s, "team", "recipient", "handoff_respond", map[string]any{"handoff_id": "next", "status": "accepted"})
	call(t, s, "team", "administrator", "redact", map[string]any{"event_id": handoff.ID})
	inbox = call(t, s, "team", "recipient", "inbox", nil).([]Record)
	if len(inbox) != 1 || inbox[0].Status != "accepted" || inbox[0].Title != "" || inbox[0].ContextMD != "" || inbox[0].Refs != nil || inbox[0].RedactedAt == nil {
		t.Fatalf("redaction did not preserve lifecycle and erase context: %#v", inbox)
	}
	call(t, s, "team", "recipient", "handoff_respond", map[string]any{"handoff_id": "next", "status": "done", "result_md": "Completed"})
	args["id"] = handoff.ID
	retried := call(t, s, "team", "author", "handoff", args).(Event)
	if retried.BodyMD != "" || retried.RedactedAt == nil {
		t.Fatalf("duplicate returned removed text: %#v", retried)
	}
	for _, fragment := range []string{"Context to be erased", "branch-to-be-erased", "Outline"} {
		result := call(t, s, "team", "recipient", "search", map[string]any{"query": fragment}).(EventPage)
		if len(result.Events) != 0 {
			t.Fatalf("search found removed text %q", fragment)
		}
	}
	checkStatus(t, s, "team", "recipient", "note", map[string]any{"body_md": "Bearer " + strings.Repeat("A", 30)}, 400)
	checkStatus(t, s, "team", "recipient", "task_update", map[string]any{"title": "Keep this private", "refs": map[string]any{"api_key": strings.Repeat("A", 30)}}, 400)
}

func TestExactTaskReplayPrecedesCAS(t *testing.T) {
	s, _ := newSQLite(t)
	call(t, s, "team", "author", "task_update", map[string]any{"task_id": "next", "title": "Follow up"})
	args := map[string]any{"id": "01J9VY31X4A9Y4DG6D6T6YPCMF", "task_id": "next", "version": 1}
	original := call(t, s, "team", "owner", "task_claim", args).(Event)
	call(t, s, "team", "owner", "task_update", map[string]any{"task_id": "next", "version": 2, "state": "done"})
	duplicate := call(t, s, "team", "owner", "task_claim", args).(Event)
	if !reflect.DeepEqual(original, duplicate) {
		t.Fatalf("retry differed after task advanced: %#v != %#v", original, duplicate)
	}
	args["version"] = 3
	checkStatus(t, s, "team", "owner", "task_claim", args, 409)
	if page := call(t, s, "team", "owner", "events", nil).(EventPage); page.Watermark != 3 || len(page.Events) != 3 {
		t.Fatalf("replays changed committed sequence: %#v", page)
	}
}

func TestDecisionSupersessionAndHandoffExpiry(t *testing.T) {
	s, _ := newSQLite(t)
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	call(t, s, "team", "first", "decide", map[string]any{"decision_id": "earlier", "title": "First", "rationale": "Evidence"})
	call(t, s, "team", "second", "decide", map[string]any{"decision_id": "later", "title": "Second", "rationale": "New evidence", "supersedes": "earlier"})
	prior := call(t, s, "team", "reader", "decision", map[string]any{"decision_id": "earlier"}).(Record)
	if prior.Status != "superseded" || prior.SupersededBy != "later" || prior.DecidedBy != "first" || prior.Rationale != "Evidence" {
		t.Fatalf("supersession did not preserve the prior decision: %#v", prior)
	}
	call(t, s, "team", "first", "handoff", map[string]any{"handoff_id": "expires", "title": "Follow up", "context_md": "Inspect the migration", "expires_in_seconds": 1})
	now = now.Add(time.Second)
	checkStatus(t, s, "team", "reader", "handoff_respond", map[string]any{"handoff_id": "expires", "status": "accepted"}, 409)
	if inbox := call(t, s, "team", "reader", "inbox", nil).([]Record); len(inbox) != 0 {
		t.Fatalf("expired handoff remained actionable: %#v", inbox)
	}
}

func TestReportProgressReplaysAcrossNoteNames(t *testing.T) {
	if Tools["report_progress"] != "state:write" {
		t.Fatal("report_progress must require a workspace write grant")
	}
	for _, first := range []string{"note", "report_progress"} {
		t.Run(first, func(t *testing.T) {
			s, reopen := newSQLite(t)
			args := map[string]any{"id": "01ARZ3NDEKTSV4RRFFQ69G5FAV", "body_md": "Backfill finished. Checking row counts next."}
			event := call(t, s, "team", "writer", first, args).(Event)
			s = reopen()
			for _, name := range []string{"note", "report_progress"} {
				retry := call(t, s, "team", "writer", name, args).(Event)
				if !reflect.DeepEqual(event, retry) {
					t.Fatalf("%s retry returned %+v, want %+v", name, retry, event)
				}
			}
			brief := call(t, s, "team", "reader", "brief", nil).(Brief)
			if len(brief.Events) != 1 || brief.Events[0].Kind != "note" || brief.Events[0].BodyMD != args["body_md"] || brief.Events[0].Agent != "writer" {
				t.Fatalf("unexpected checkpoint in reader brief: %+v", brief)
			}
			checkStatus(t, s, "team", "other", "report_progress", args, 409)
			args["body_md"] = "New checkpoint"
			checkStatus(t, s, "team", "writer", "report_progress", args, 409)
		})
	}
}
