package state

import (
	"database/sql"
	"encoding/json"
	"errors"
	"unicode/utf8"
)

// preview bounds bytes on rune boundaries. The caller separately budgets the
// JSON encoding, including escaping. Truncation is explicit in each result.
func preview(value string, limit int, truncated *bool) string {
	if len(value) <= limit {
		return value
	}
	for !utf8.RuneStart(value[limit]) {
		limit--
	}
	*truncated = true
	return value[:limit]
}

func summarizeEvent(event Event) Event {
	event.BodyMD = preview(event.BodyMD, 160, &event.Truncated)
	for key, value := range event.Data {
		switch key {
		case "title":
			event.Data[key] = preview(str(event.Data, key), 96, &event.Truncated)
		case "refs", "data", "senders":
			if jsonSize(value) > 128 {
				delete(event.Data, key)
				event.Truncated = true
			}
		}
	}
	return event
}

func summarizeRecord(record Record) Record {
	record.Title = preview(record.Title, 96, &record.Truncated)
	record.Rationale = preview(record.Rationale, 96, &record.Truncated)
	record.ContextMD = preview(record.ContextMD, 96, &record.Truncated)
	record.ResultMD = preview(record.ResultMD, 96, &record.Truncated)
	if record.Refs != nil && jsonSize(record.Refs) > 128 {
		record.Refs = nil
		record.Truncated = true
	}
	return record
}

// eventDetail pages the canonical JSON representation of one event without
// changing the reader's cursor. Offsets are byte indexes, always at rune starts.
func (o operation) eventDetail() (map[string]any, error) {
	id := str(o.args, "event_id")
	_, bySequence := o.args["seq"]
	if (id != "") == bySequence {
		return nil, problem(400, "provide exactly one event ID or sequence")
	}
	var event Event
	var err error
	if bySequence {
		event, err = scanEvent(o.row(`SELECT `+eventColumns+` FROM qw_state_event WHERE workspace = ? AND seq = ?`, o.workspace, integer(o.args, "seq", 0)))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, problem(404, "event not found")
		}
	} else {
		event, err = o.eventByID(id)
	}
	if err != nil {
		return nil, err
	}
	document, err := json.Marshal(event)
	if err != nil {
		return nil, err
	}
	offset := integer(o.args, "offset", 0)
	if offset > int64(len(document)) || (offset < int64(len(document)) && !utf8.RuneStart(document[offset])) {
		return nil, problem(400, "invalid event detail offset")
	}
	end := min(int(offset)+1024, len(document))
	for end < len(document) && !utf8.RuneStart(document[end]) {
		end--
	}
	return map[string]any{"workspace": o.workspace, "event_id": event.ID, "seq": event.Seq, "offset": offset,
		"next_offset": end, "total_bytes": len(document), "has_more": end < len(document), "text": string(document[offset:end])}, nil
}
