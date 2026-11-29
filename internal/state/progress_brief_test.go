package state

import (
	"strings"
	"testing"
)

func TestProgressSnapshotOutsideUnreadPage(t *testing.T) {
	s, _ := newSQLite(t)
	for range 16 {
		call(t, s, "team", "earlier", "note", map[string]any{"body_md": "Old update"})
	}
	create := func(workspace, body string) Event {
		return call(t, s, workspace, "worker", "note", map[string]any{"body_md": body}).(Event)
	}
	old := create("team", "Previous checkpoint")
	fresh := create("team", strings.Repeat("Export verified. ", 40))
	create("other", "Unrelated workspace")
	read := func() Brief { return call(t, s, "team", "reader", "brief", nil).(Brief) }
	b := read()
	p := b.LatestProgress
	if p == nil || p.Seq != fresh.Seq || p.ID != fresh.ID || p.Agent != "worker" || !p.Truncated || p.BodyMD == "" || !strings.HasPrefix(fresh.BodyMD, p.BodyMD) {
		t.Fatalf("unexpected checkpoint: %#v", p)
	}
	if b.Watermark != int64(len(b.Events)) || b.Watermark >= p.Seq || jsonSize(b) > startupBriefBytes {
		t.Fatalf("invalid bounded unread page: %#v", b)
	}
	for _, args := range []map[string]any{{"limit": 1}, {"limit": 1, "token_budget": 1000}} {
		page := call(t, s, "team", "paged-reader", "brief", args).(Brief)
		if page.LatestProgress == nil || page.LatestProgress.ID != fresh.ID || page.Watermark != 1 {
			t.Fatalf("explicit page lost its checkpoint or advanced past an unread event: %+v", page)
		}
		checkStatus(t, s, "team", "paged-reader", "ack", map[string]any{"seq": fresh.Seq}, 409)
	}
	checkStatus(t, s, "team", "reader", "ack", map[string]any{"seq": p.Seq}, 409)
	call(t, s, "team", "administrator", "redact", map[string]any{"event_id": fresh.ID})
	if p = read().LatestProgress; p == nil || p.ID != old.ID || p.BodyMD != old.BodyMD {
		t.Fatalf("checkpoint after redaction: %#v", p)
	}
	for b = read(); ; b = read() {
		call(t, s, "team", "reader", "ack", map[string]any{"seq": b.Watermark})
		if old.Seq > b.LastAckSeq && old.Seq <= b.Watermark && (b.LatestProgress != nil || b.LatestProgressSeq != old.Seq) {
			t.Fatal("unread checkpoint should be referenced by sequence")
		}
		if !b.HasMore {
			break
		}
	}
	if p = read().LatestProgress; p == nil || p.ID != old.ID {
		t.Fatal("returning reader lost the checkpoint")
	}
}
