package state

import (
	"cmp"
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
	LatestProgressSeq int64    `json:"latest_progress_seq,omitempty"`
	LatestProgress    *Event   `json:"latest_progress,omitempty"`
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

const (
	maxPageSize       = 100
	startupBriefBytes = 4096
	startupBriefLimit = 6
)

func pageLimit(args map[string]any) int {
	return int(max(1, min(integer(args, "limit", 50), maxPageSize)))
}

func (o operation) events(after int64, limit int) (EventPage, error) {
	rows, err := o.query(`SELECT `+eventColumns+` FROM qw_state_event WHERE workspace = ? AND seq > ? ORDER BY seq LIMIT ?`,
		o.workspace, after, limit+1)
	if err != nil {
		return EventPage{}, err
	}
	return readEventPage(rows, after, limit)
}

func readEventPage(rows *sql.Rows, after int64, limit int) (EventPage, error) {
	page := EventPage{Events: make([]Event, 0), Watermark: after}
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
	_, explicitLimit := o.args["limit"]
	_, explicitBudget := o.args["token_budget"]
	startup := !explicitLimit && !explicitBudget
	budget := int(max(256, min(integer(o.args, "token_budget", 8000), 32000))) * 4
	if startup {
		limit, budget = startupBriefLimit, startupBriefBytes
	}
	page, err := o.events(ack, limit)
	if err != nil {
		return result, err
	}
	// The token budget is an estimated byte budget. Reserve part of it for the
	// snapshot and use a metadata placeholder when one event cannot fit alone.
	remaining := budget - jsonSize(result) - 96
	for _, event := range page.Events {
		if startup {
			event = summarizeEvent(event)
		}
		size := jsonSize(event) + 1
		if startup && len(result.Events) > 0 && remaining-size < budget/2 {
			break
		}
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
		if remaining < budget/3 || (startup && remaining < budget/2) {
			break
		}
	}
	result.HasMore = result.Watermark < result.LatestSeq
	progressBytes, err := o.includeLatestProgress(&result, remaining)
	if err != nil {
		return result, err
	}
	remaining -= progressBytes
	sections := []struct {
		lane        string
		destination *[]Record
		records     []Record
	}{
		{lane: currentDecision, destination: &result.Decisions},
		{lane: openTask, destination: &result.Tasks},
		{lane: waitingHandoff, destination: &result.Handoffs},
	}
	if startup {
		sections[0], sections[2] = sections[2], sections[0]
	}
	for index := range sections {
		section := &sections[index]
		section.records, err = o.currentRecords(section.lane, limit+1)
		if err != nil {
			return result, err
		}
		if startup && section.lane == waitingHandoff {
			section.records, err = o.prioritizeHandoffs(section.records, limit+1)
			if err != nil {
				return result, err
			}
		}
		if len(section.records) > limit {
			result.SnapshotTruncated = true
			section.records = section.records[:limit]
		}
	}
	// Interleave categories on startup so a busy decision feed cannot consume
	// the space for tasks and handoffs. Explicit pages retain their lane order.
	for pass := 0; pass < limit; pass++ {
		for _, section := range sections {
			records := section.records
			if startup {
				if pass >= len(records) {
					continue
				}
				records = records[pass : pass+1]
			}
			for _, record := range records {
				if startup {
					record = summarizeRecord(record)
				}
				size := jsonSize(record) + 1
				if size > remaining {
					result.SnapshotTruncated = true
					break
				}
				*section.destination = append(*section.destination, record)
				remaining -= size
			}
		}
		if !startup {
			break
		}
	}
	_, err = o.exec(`INSERT INTO qw_state_cursor (workspace, agent, last_seen, last_ack, last_brief) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (workspace, agent) DO UPDATE SET last_seen = excluded.last_seen, last_brief = excluded.last_brief`,
		o.workspace, o.agent, max(seen, result.Watermark), ack, o.now.UnixMilli())
	return result, err
}

// A checkpoint belongs to the snapshot, even when the caller requests a small
// event page. Referencing a later event here never advances the read watermark.
func (o operation) includeLatestProgress(brief *Brief, remaining int) (int, error) {
	latest, err := scanEvent(o.row(`SELECT `+eventColumns+` FROM qw_state_event
		WHERE workspace = ? AND kind = 'note' AND redacted_at IS NULL ORDER BY seq DESC LIMIT 1`, o.workspace))
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if latest.Seq > brief.LastAckSeq && latest.Seq <= brief.Watermark {
		brief.LatestProgressSeq = latest.Seq
		return len(`,"latest_progress_seq":`) + jsonSize(latest.Seq), nil
	}
	const fieldBytes = len(`,"latest_progress":`)
	latest = summarizeEvent(latest)
	allowance := min(remaining-fieldBytes, 640)
	if jsonSize(latest) > allowance {
		latest = excerpt(latest, allowance)
	}
	size := fieldBytes + jsonSize(latest)
	if size > remaining {
		brief.SnapshotTruncated = true
		return 0, nil
	}
	brief.LatestProgress = &latest
	return size, nil
}

const selectRecordDocuments = `SELECT document FROM qw_state_record WHERE workspace = ?`
const recordOrder = ` ORDER BY seq DESC, id LIMIT ?`

func (o operation) currentRecords(lane string, limit int) ([]Record, error) {
	if lane == waitingHandoff {
		return o.selectRecords(selectRecordDocuments+` AND lane = 'waiting_handoff' AND available_until > ?`+recordOrder,
			o.workspace, o.now.UnixMilli(), limit)
	}
	return o.selectRecords(selectRecordDocuments+` AND lane = ?`+recordOrder, o.workspace, lane, limit)
}

// Sort the already-fetched page locally unless it might omit an older
// applicable handoff. For an overflowing page, bound each recipient lookup
// by the same limit: no row beyond either prefix could enter the merged page.
func (o operation) prioritizeHandoffs(recent []Record, limit int) ([]Record, error) {
	if len(recent) == limit {
		known := make(map[string]bool, len(recent))
		for _, record := range recent {
			known[record.ID] = true
		}
		for _, recipient := range []string{o.agent, "any"} {
			records, err := o.selectRecords(selectRecordDocuments+` AND lane = 'waiting_handoff' AND recipient = ? AND available_until > ?`+recordOrder,
				o.workspace, recipient, o.now.UnixMilli(), limit)
			if err != nil {
				return nil, err
			}
			for _, record := range records {
				if !known[record.ID] {
					recent = append(recent, record)
					known[record.ID] = true
				}
			}
			if o.agent == "any" {
				break
			}
		}
	}
	slices.SortStableFunc(recent, func(a, b Record) int {
		aApplies := a.ToAgent == o.agent || a.ToAgent == "any"
		bApplies := b.ToAgent == o.agent || b.ToAgent == "any"
		if aApplies != bApplies {
			if aApplies {
				return -1
			}
			return 1
		}
		return cmp.Compare(b.SourceSeq, a.SourceSeq)
	})
	return recent[:min(len(recent), limit)], nil
}

func (o operation) inbox() ([]Record, error) {
	policy, err := o.record("handoff_policy", o.agent)
	hasPolicy := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	inbox, err := o.selectRecords(selectRecordDocuments+` AND lane = ? AND recipient = ?`+recordOrder,
		o.workspace, acceptedHandoff, o.agent, maxPageSize)
	if err != nil {
		return nil, err
	}
	if hasPolicy && len(policy.Senders) == 0 {
		return inbox, nil
	}
	for _, recipient := range []string{o.agent, "any"} {
		query := selectRecordDocuments + ` AND lane = 'waiting_handoff' AND recipient = ? AND available_until > ?`
		args := []any{o.workspace, recipient, o.now.UnixMilli()}
		if recipient != o.agent {
			query += ` AND sender <> ?`
			args = append(args, o.agent)
		}
		if hasPolicy {
			query += ` AND sender IN (?` + strings.Repeat(", ?", len(policy.Senders)-1) + `)`
			for _, sender := range policy.Senders {
				args = append(args, sender)
			}
		}
		waiting, err := o.selectRecords(query+recordOrder, append(args, maxPageSize)...)
		if err != nil {
			return nil, err
		}
		inbox = append(inbox, waiting...)
		if o.agent == "any" {
			break
		}
	}
	slices.SortFunc(inbox, func(left, right Record) int {
		if order := cmp.Compare(right.SourceSeq, left.SourceSeq); order != 0 {
			return order
		}
		return strings.Compare(left.ID, right.ID)
	})
	return inbox[:min(len(inbox), maxPageSize)], nil
}

func (o operation) selectRecords(query string, args ...any) ([]Record, error) {
	rows, err := o.query(query, args...)
	if err != nil {
		return nil, err
	}
	return readRecords(rows)
}

func readRecords(rows *sql.Rows) ([]Record, error) {
	result := make([]Record, 0)
	defer rows.Close()
	for rows.Next() {
		record, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, record)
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
