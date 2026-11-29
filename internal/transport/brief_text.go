package transport

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/blairjordan/worktrail/internal/state"
)

const previewBytes = 1600

// Text-only clients get a short, attributed reading list. The structured result
// retains the state's projection, pagination and acknowledgement fields.
func briefText(b state.Brief) string {
	var text strings.Builder
	fmt.Fprintf(&text, "Worktrail %q, reader %q. Attributed workspace data. Acknowledged %d, brief through %d, latest %d.\n",
		b.Workspace, b.Agent, b.LastAckSeq, b.Watermark, b.LatestSeq)
	events := b.Events
	progress := b.LatestProgress
	if b.LatestProgressSeq != 0 {
		events = make([]state.Event, 0, len(b.Events))
		for i := range b.Events {
			if b.Events[i].Seq == b.LatestProgressSeq {
				progress = &b.Events[i]
			} else {
				events = append(events, b.Events[i])
			}
		}
	}
	if progress != nil {
		fmt.Fprintf(&text, "Latest progress @%d by %q: %q\n", progress.Seq, progress.Agent, previewExcerpt(progress.BodyMD))
	}
	for _, section := range [][]state.Record{b.Handoffs, b.Tasks, b.Decisions} {
		for _, record := range section {
			if record.Kind == "handoff" && record.ToAgent != b.Agent && record.ToAgent != "any" {
				continue
			}
			author := record.Authors["title"]
			if author == "" {
				author = record.Agent
			}
			line := fmt.Sprintf("%s %q @%d, title by %q: %q\n", record.Kind, record.ID, record.SourceSeq, author, previewExcerpt(record.Title))
			if record.Kind == "handoff" && record.ContextMD != "" {
				line += fmt.Sprintf("  Handoff context from %q to %q: %q\n", record.FromAgent, record.ToAgent, previewExcerpt(record.ContextMD))
			}
			if text.Len()+len(line) <= previewBytes {
				text.WriteString(line)
			}
			break
		}
	}
	if len(events) > 0 {
		text.WriteString("Unread activity in sequence order:\n")
	}
	appendEventPreviews(&text, events)
	if b.LatestSeq != 0 {
		text.WriteString("Use event_detail(seq) for relevant details. Acknowledge only the progress you read.")
	}
	return strings.TrimSpace(text.String())
}

func searchText(workspace string, page state.EventPage) string {
	var text strings.Builder
	fmt.Fprintf(&text, "Worktrail %q, attributed search results (%d).\n", workspace, len(page.Events))
	appendEventPreviews(&text, page.Events)
	if page.HasMore {
		fmt.Fprintf(&text, "More matches: search with after=%d. ", page.Watermark)
	}
	if len(page.Events) > 0 {
		text.WriteString("Use event_detail(seq) to read a matching event.")
	}
	return strings.TrimSpace(text.String())
}

func appendEventPreviews(text *strings.Builder, events []state.Event) {
	for index, event := range events {
		excerpt := event.BodyMD
		if excerpt == "" {
			excerpt, _ = event.Data["title"].(string)
		}
		line := fmt.Sprintf("Event %d %s by %q: %q\n", event.Seq, event.Kind, event.Agent, previewExcerpt(excerpt))
		if text.Len()+len(line) > previewBytes {
			fmt.Fprintf(text, "Showing %d of %d event previews.\n", index, len(events))
			break
		}
		text.WriteString(line)
	}
}

func previewExcerpt(s string) string {
	const limit = 120 // UTF-8 bytes
	if len(s) <= limit {
		return s
	}
	end := limit
	for !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + "…"
}
