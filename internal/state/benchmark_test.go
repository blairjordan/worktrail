package state

import (
	"context"
	"fmt"
	"testing"
)

// BenchmarkSQLiteWorkspace measures Store.Call on a populated SQLite WAL
// database. Setup, authentication, HTTP, and response encoding are outside the
// measurement. Brief includes its normal cursor transaction.
func BenchmarkSQLiteWorkspace(b *testing.B) {
	const workspace = "sample"
	const notes = 2000
	const records = 20
	const delta = 20
	s, _ := newSQLite(b)
	for i := 0; i < 5; i++ {
		call(b, s, workspace, "author", "decide", map[string]any{
			"title": fmt.Sprintf("Decision %d", i), "rationale": "Keep the project on schedule and document changes for review.",
		})
		call(b, s, workspace, "author", "handoff", map[string]any{
			"title": fmt.Sprintf("Handoff %d", i), "context_md": "Review the current branch and summarize any open questions.",
		})
	}
	for i := 0; i < 10; i++ {
		call(b, s, workspace, "author", "task_update", map[string]any{"title": fmt.Sprintf("Open task %d", i)})
	}
	for i := 0; i < notes; i++ {
		body := fmt.Sprintf("Checkpoint %04d: The project review is on schedule. Continue work on the deployed application and record any open questions.", i)
		if i%25 == 0 {
			body += " The archive rotation was completed during this review."
		}
		call(b, s, workspace, "author", "note", map[string]any{"body_md": body})
	}
	const lastAck = records + notes - delta
	if _, err := s.db.Exec(`INSERT INTO qw_state_cursor (workspace, agent, last_seen, last_ack, last_brief) VALUES (?, ?, ?, ?, ?)`,
		workspace, "reader", lastAck, lastAck, 0); err != nil {
		b.Fatal(err)
	}
	searchArgs := map[string]any{"query": "archive rotation", "limit": 25}
	brief := call(b, s, workspace, "reader", "brief", nil).(Brief)
	search := call(b, s, workspace, "reader", "search", searchArgs).(EventPage)
	if len(brief.Events) != delta || len(brief.Decisions)+len(brief.Tasks)+len(brief.Handoffs) != records || len(search.Events) != 25 || !search.HasMore {
		b.Fatal("invalid benchmark fixture")
	}
	ctx := context.Background()
	b.Run("Brief", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := s.Call(ctx, workspace, "reader", "brief", nil); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Search", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := s.Call(ctx, workspace, "reader", "search", searchArgs); err != nil {
				b.Fatal(err)
			}
		}
	})
}
