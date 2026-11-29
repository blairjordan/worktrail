package transport

import (
	"strings"
	"testing"

	"github.com/blairjordan/worktrail/internal/state"
)

func TestBriefTextHighlightsCheckpointWithinUnreadPage(t *testing.T) {
	b := state.Brief{LatestProgressSeq: 5}
	for seq := int64(1); seq <= 6; seq++ {
		b.Events = append(b.Events, state.Event{Seq: seq, Kind: "message", BodyMD: strings.Repeat("<", 160)})
	}
	b.Events[4] = state.Event{Seq: 5, Kind: "note", Agent: "worker", BodyMD: "Parser verified"}
	out := briefText(b)
	if !strings.Contains(out, "Latest progress @5 by \"worker\": \"Parser verified\"") || strings.Count(out, "Parser verified") != 1 {
		t.Fatalf("checkpoint preview: %s", out)
	}
}
