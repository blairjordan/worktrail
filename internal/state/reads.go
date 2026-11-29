package state

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"
)

// EventPage contains a contiguous workspace delta.
type EventPage struct {
	Events    []Event `json:"events"`
	Watermark int64   `json:"watermark"`
	HasMore   bool    `json:"has_more"`
}

// Brief describes a workspace snapshot and the next page of unacknowledged events.
type Brief struct {
	Workspace         string   `json:"workspace"`
	Agent             string   `json:"agent"`
	Decisions         []Record `json:"decisions"`
	Tasks             []Record `json:"tasks"`
	Handoffs          []Record `json:"handoffs"`
	Events            []Event  `json:"events"`
	Watermark         int64    `json:"watermark"`
	LastAckSeq        int64    `json:"last_ack_seq"`
	LatestSeq         int64    `json:"latest_seq"`
	HasMore           bool     `json:"has_more"`
	SnapshotTruncated bool     `json:"snapshot_truncated,omitempty"`
}

const maxPageSize = 100

func pageLimit(args map[string]any) int {
	return int(max(1, min(integer(args, "limit", 50), maxPageSize)))
}

func (o operation) events(after int64, limit int) (EventPage, error) {
	return o.eventPage(after, limit, "")
}

func (o operation) search() (EventPage, error) {
	query := strings.ToLower(strings.TrimSpace(str(o.args, "query")))
	query = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(query)
	return o.eventPage(0, pageLimit(o.args), "%"+query+"%")
}

func (o operation) eventPage(after int64, limit int, pattern string) (EventPage, error) {
	page := EventPage{Events: make([]Event, 0), Watermark: after}
	query := `SELECT ` + eventColumns + ` FROM qw_state_event WHERE workspace = ? AND seq > ?`
	args := []any{o.workspace, after}
	if pattern != "" {
		query += ` AND (LOWER(body_md) LIKE ? ESCAPE '!' OR LOWER(data) LIKE ? ESCAPE '!' OR LOWER(subject_id) LIKE ? ESCAPE '!')`
		args = append(args, pattern, pattern, pattern)
	}
	rows, err := o.query(query+` ORDER BY seq LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(page.Events) == limit {
			page.HasMore = true
			break
		}
		event, err := scanEvent(rows)
		if err != nil {
			return page, err
		}
		page.Events = append(page.Events, event)
		page.Watermark = event.Seq
	}
	return page, rows.Err()
}

func (o operation) cursor() (seen, ack int64, err error) {
	err = o.row(`SELECT last_seen, last_ack FROM qw_state_cursor WHERE workspace = ? AND agent = ?`, o.workspace, o.agent).Scan(&seen, &ack)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}

func (o operation) ack() (map[string]int64, error) {
	seen, prior, err := o.cursor()
	if err != nil {
		return nil, err
	}
	requested := integer(o.args, "seq", 0)
	if requested > seen {
		return nil, problem(409, "sequence exceeds the last brief watermark")
	}
	if requested > prior {
		if _, err := o.exec(`UPDATE qw_state_cursor SET last_ack = ? WHERE workspace = ? AND agent = ?`, requested, o.workspace, o.agent); err != nil {
			return nil, err
		}
	}
	return map[string]int64{"last_ack_seq": max(requested, prior)}, nil
}

func (o operation) brief() (Brief, error) {
	result := Brief{Workspace: o.workspace, Agent: o.agent, Decisions: []Record{}, Tasks: []Record{}, Handoffs: []Record{}, Events: []Event{}}
	if err := o.row(`SELECT seq FROM qw_state_workspace WHERE workspace = ?`, o.workspace).Scan(&result.LatestSeq); err != nil {
		return result, err
	}
	seen, ack, err := o.cursor()
	if err != nil {
		return result, err
	}
	result.Watermark, result.LastAckSeq = ack, ack
	limit := pageLimit(o.args)
	page, err := o.events(ack, limit)
	if err != nil {
		return result, err
	}
	// The token budget is an estimated byte budget. Reserve part of it for the
	// snapshot and use a metadata placeholder when one event cannot fit alone.
	budget := int(max(256, min(integer(o.args, "token_budget", 8000), 32000))) * 4
	remaining := budget - jsonSize(result) - 96
	for _, event := range page.Events {
		size := jsonSize(event) + 1
		if size > remaining || size > budget*2/3 {
			if len(result.Events) > 0 {
				break
			}
			event = excerpt(event, min(remaining, budget*2/3)-1)
			size = jsonSize(event) + 1
		}
		result.Events = append(result.Events, event)
		result.Watermark = event.Seq
		remaining -= size
		if remaining < budget/3 {
			break
		}
	}
	result.HasMore = result.Watermark < result.LatestSeq
	for _, section := range []struct {
		kind        string
		destination *[]Record
		keep        func(Record) bool
	}{
		{"decision", &result.Decisions, func(record Record) bool { return record.Status != "superseded" }},
		{"task", &result.Tasks, func(record Record) bool { return record.State != "done" }},
		{"handoff", &result.Handoffs, func(record Record) bool { return record.Status == "waiting" && !expired(record, o.now) }},
	} {
		records, err := o.records(section.kind, limit+1, section.keep)
		if err != nil {
			return result, err
		}
		for index, record := range records {
			size := jsonSize(record) + 1
			if index == limit || size > remaining {
				result.SnapshotTruncated = true
				break
			}
			*section.destination = append(*section.destination, record)
			remaining -= size
		}
	}
	_, err = o.exec(`INSERT INTO qw_state_cursor (workspace, agent, last_seen, last_ack, last_brief) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (workspace, agent) DO UPDATE SET last_seen = excluded.last_seen, last_brief = excluded.last_brief`,
		o.workspace, o.agent, max(seen, result.Watermark), ack, o.now.UnixMilli())
	return result, err
}

func (o operation) inbox() ([]Record, error) {
	policy, err := o.record("handoff_policy", o.agent)
	hasPolicy := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return o.records("handoff", maxPageSize, func(record Record) bool {
		if record.Status == "accepted" {
			return record.RecipientAgent == o.agent
		}
		if record.Status != "waiting" || expired(record, o.now) {
			return false
		}
		addressed := record.ToAgent == o.agent || record.ToAgent == "any" && record.FromAgent != o.agent
		return addressed && (!hasPolicy || slices.Contains(policy.Senders, record.FromAgent))
	})
}

func (o operation) records(kind string, limit int, keep func(Record) bool) ([]Record, error) {
	result := make([]Record, 0)
	rows, err := o.query(`SELECT document FROM qw_state_record WHERE workspace = ? AND kind = ? ORDER BY seq DESC, id`, o.workspace, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		record, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		if keep(record) {
			result = append(result, record)
			if len(result) == limit {
				break
			}
		}
	}
	return result, rows.Err()
}

func jsonSize(value any) int {
	data, _ := json.Marshal(value)
	return len(data)
}

// excerpt keeps a bounded UTF-8 preview even when the full event cannot fit.
func excerpt(event Event, budget int) Event {
	body := event.BodyMD
	event.BodyMD, event.Data, event.Truncated = "", nil, true
	// A JSON escape consumes at most six bytes per input byte.
	prefix := min(len(body), max(0, (budget-jsonSize(event))/6))
	for prefix > 0 && prefix < len(body) && !utf8.RuneStart(body[prefix]) {
		prefix--
	}
	event.BodyMD = body[:prefix]
	return event
}
