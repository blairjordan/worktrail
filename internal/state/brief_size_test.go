package state

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestStartupBriefSizeAndRecovery(t *testing.T) {
	s, _ := newSQLite(t)
	s.now = func() time.Time { return time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC) }
	const workspace = "research"
	const reader = "next-agent"
	long := strings.Repeat("Review <data> & ☀. ", 220)
	decision := call(t, s, workspace, "owner", "decide", map[string]any{"title": "Archive policy", "rationale": long}).(Event)
	call(t, s, workspace, "owner", "task_update", map[string]any{"title": "Update archive", "refs": []string{long}})
	call(t, s, workspace, "owner", "handoff", map[string]any{"title": "Review archive", "context_md": long})
	for range 12 {
		call(t, s, workspace, "owner", "note", map[string]any{"body_md": long})
	}
	full := call(t, s, workspace, "wide-agent", "brief", map[string]any{"token_budget": 8000}).(Brief)
	initial := call(t, s, workspace, reader, "brief", nil).(Brief)
	t.Logf("explicit 8000 budget %d bytes; startup %d bytes (%d events / %d decisions / %d tasks / %d handoffs)",
		jsonSize(full), jsonSize(initial), len(initial.Events), len(initial.Decisions), len(initial.Tasks), len(initial.Handoffs))
	if len(initial.Events) == 0 || !utf8.ValidString(initial.Events[0].BodyMD) || initial.Events[0].ID != decision.ID || !initial.Events[0].Truncated || decision.BodyMD != long ||
		len(initial.Decisions) != 1 || !initial.Decisions[0].Truncated || len(initial.Tasks) != 1 || !initial.Tasks[0].Truncated ||
		len(initial.Handoffs) != 1 || !initial.Handoffs[0].Truncated || jsonSize(initial) > startupBriefBytes || jsonSize(initial) >= jsonSize(full) {
		t.Fatal("startup failed to retain bounded, attributed excerpts for each lane")
	}
}

func TestStartupShowsCurrentWorkBeforeBacklogIsAcknowledged(t *testing.T) {
	s, _ := newSQLite(t)
	for range 110 {
		call(t, s, "team", "first", "note", map[string]any{"body_md": strings.Repeat("old activity ", 400)})
	}
	task := call(t, s, "team", "first", "task_update", map[string]any{"title": "Restore exports", "refs": []string{strings.Repeat("ref", 1000)}}).(Event)
	handoff := call(t, s, "team", "first", "handoff", map[string]any{"title": "Resume the export fix", "context_md": strings.Repeat("Start with the parser. ", 150), "to_agent": "next-agent"}).(Event)
	for range 9 {
		call(t, s, "team", "first", "handoff", map[string]any{"title": "Other destination", "context_md": "Review another branch.", "to_agent": "another-agent"})
	}
	b := call(t, s, "team", "next-agent", "brief", nil).(Brief)
	if len(b.Handoffs) == 0 || b.Handoffs[0].ID != handoff.SubjectID || b.Handoffs[0].Title != "Resume the export fix" || len(b.Tasks) == 0 || b.Tasks[0].ID != task.SubjectID {
		t.Fatal("startup omitted active work for the new reader")
	}
	if b.LastAckSeq != 0 || b.Watermark != int64(len(b.Events)) || b.Watermark >= task.Seq || !b.HasMore || !b.SnapshotTruncated || jsonSize(b) > startupBriefBytes {
		t.Fatalf("unread boundary %d/%d, snapshot truncated %t, bytes %d", b.Watermark, b.LatestSeq, b.SnapshotTruncated, jsonSize(b))
	}
	checkStatus(t, s, "team", "next-agent", "ack", map[string]any{"seq": handoff.Seq}, 409)
	call(t, s, "team", "next-agent", "ack", map[string]any{"seq": b.Watermark})
	next := call(t, s, "team", "next-agent", "brief", nil).(Brief)
	if next.Events[0].Seq != b.Watermark+1 {
		t.Fatal("historical events were skipped")
	}
}

func TestBoundedSearchAndEventDetail(t *testing.T) {
	s, _ := newSQLite(t)
	for range 15 {
		call(t, s, "team", "owner", "note", map[string]any{"body_md": "canary " + strings.Repeat("日☂<", 1200)})
	}
	results := call(t, s, "team", "reader", "search", map[string]any{"query": "canary"}).(EventPage)
	if len(results.Events) == 0 || !results.HasMore || !results.Events[0].Truncated || jsonSize(results) > startupBriefBytes {
		t.Fatal("unbounded search response")
	}
	next := call(t, s, "team", "reader", "search", map[string]any{"query": "canary", "after": results.Watermark}).(EventPage)
	if next.Events[0].Seq != results.Watermark+1 {
		t.Fatal("search page skipped a match")
	}
	original := call(t, s, "team", "reader", "events", map[string]any{"limit": 1}).(EventPage).Events[0]
	var rebuilt strings.Builder
	offset := 0
	for {
		page := call(t, s, "team", "reader", "event_detail", map[string]any{"event_id": original.ID, "offset": offset}).(map[string]any)
		text := page["text"].(string)
		if !utf8.ValidString(text) || len(text) > 1024 || len(text) == 0 {
			t.Fatal("invalid event slice")
		}
		rebuilt.WriteString(text)
		offset = page["next_offset"].(int)
		if !page["has_more"].(bool) {
			break
		}
	}
	raw, _ := json.Marshal(original)
	if rebuilt.String() != string(raw) {
		t.Fatal("event detail did not reconstruct the exact event")
	}
	bySeq := call(t, s, "team", "reader", "event_detail", map[string]any{"seq": original.Seq}).(map[string]any)
	if bySeq["event_id"] != original.ID {
		t.Fatal("projection sequence did not resolve")
	}
	invalid := strings.Index(string(raw), "日") + 1
	checkStatus(t, s, "team", "reader", "event_detail", map[string]any{"event_id": original.ID, "offset": invalid}, 400)
	checkStatus(t, s, "other", "reader", "event_detail", map[string]any{"event_id": original.ID}, 404)
	checkStatus(t, s, "team", "reader", "event_detail", map[string]any{"event_id": original.ID, "seq": 1}, 400)
	checkStatus(t, s, "team", "reader", "ack", map[string]any{"seq": 1}, 409)
}

func TestStartupHandoffPriorityUnderBytePressure(t *testing.T) {
	for _, count := range []int{4, 12} {
		for _, newest := range []string{"returning-agent", "any"} {
			t.Run(fmt.Sprintf("%d-waiting/newest-%s", count, newest), func(t *testing.T) {
				s, _ := newSQLite(t)
				const reader = "returning-agent"
				// Leave a full first page of unread activity. Escaping doubles
				// down on byte pressure without requiring a big database.
				for range 8 {
					call(t, s, "team", "teammate", "note", map[string]any{"body_md": strings.Repeat("<", 512)})
				}
				create := func(sender, recipient string) Event {
					return call(t, s, "team", sender, "handoff", map[string]any{
						"to_agent": recipient, "title": strings.Repeat("<", 96), "context_md": strings.Repeat("&", 96),
					}).(Event)
				}
				if newest == reader {
					create(reader, "any")
				} else {
					create("teammate", reader)
				}
				sender := "teammate"
				if newest == "any" {
					sender = reader
				}
				wanted := create(sender, newest)
				for range count - 2 {
					create("teammate", "other-agent")
				}
				for range 2 {
					brief := call(t, s, "team", reader, "brief", nil).(Brief)
					if len(brief.Handoffs) == 0 || brief.Handoffs[0].ID != wanted.SubjectID ||
						!brief.SnapshotTruncated || jsonSize(brief) > startupBriefBytes {
						t.Fatalf("latest applicable handoff %s missing from bounded snapshot %v", wanted.SubjectID, recordIDs(brief.Handoffs))
					}
					call(t, s, "team", reader, "ack", map[string]any{"seq": brief.Watermark})
				}
			})
		}
	}
}
