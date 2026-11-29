package state

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Record is the current projection of events about one workspace subject.
// Agent identifies the creator. Authors identifies the writer of each text field.
type Record struct {
	Workspace      string            `json:"workspace"`
	Agent          string            `json:"agent"`
	ID             string            `json:"id"`
	Kind           string            `json:"kind"`
	SourceSeq      int64             `json:"source_seq"`
	Authors        map[string]string `json:"authors,omitempty"`
	Title          string            `json:"title,omitempty"`
	Rationale      string            `json:"rationale,omitempty"`
	Status         string            `json:"status,omitempty"`
	DecidedBy      string            `json:"decided_by,omitempty"`
	SupersededBy   string            `json:"superseded_by,omitempty"`
	State          string            `json:"state,omitempty"`
	OwnerAgent     string            `json:"owner_agent,omitempty"`
	LeaseUntil     *time.Time        `json:"lease_until,omitempty"`
	Version        int64             `json:"version,omitempty"`
	Refs           any               `json:"refs,omitempty"`
	FromAgent      string            `json:"from_agent,omitempty"`
	ToAgent        string            `json:"to_agent,omitempty"`
	RecipientAgent string            `json:"recipient_agent,omitempty"`
	ContextMD      string            `json:"context_md,omitempty"`
	ResultMD       string            `json:"result_md,omitempty"`
	ExpiresAt      *time.Time        `json:"expires_at,omitempty"`
	Senders        []string          `json:"senders,omitempty"`
	Truncated      bool              `json:"truncated,omitempty"`
	RedactedAt     *time.Time        `json:"redacted_at,omitempty"`
}

func projectionKind(eventKind string) (kind, action string) {
	kind, action, _ = strings.Cut(eventKind, ".")
	switch kind {
	case "decision", "task", "handoff":
		if eventKind == "handoff.allow" {
			kind = "handoff_policy"
		}
		return kind, action
	default:
		return "", ""
	}
}

func (o operation) project(event Event) error {
	kind, action := projectionKind(event.Kind)
	if kind == "" {
		return nil
	}
	record, err := o.record(kind, event.SubjectID)
	if errors.Is(err, sql.ErrNoRows) {
		record = Record{Workspace: event.Workspace, Agent: event.Agent, ID: event.SubjectID, Kind: kind}
	} else if err != nil {
		return err
	}
	record.SourceSeq = event.Seq
	if event.RedactedAt != nil {
		record.RedactedAt = event.RedactedAt
	}
	switch kind {
	case "decision":
		record.Status, record.Rationale, record.DecidedBy = action, event.BodyMD, event.Agent
		record.attribute("rationale", event.Agent, event.BodyMD != "")
		if previousID := str(event.Data, "supersedes"); previousID != "" {
			previous, err := o.requireRecord("decision", previousID)
			if err != nil {
				return err
			}
			previous.Status, previous.SupersededBy, previous.SourceSeq = "superseded", record.ID, event.Seq
			if err := o.saveRecord(previous); err != nil {
				return err
			}
		}
	case "task":
		record.Version = integer(event.Data, "version", 0)
		if action == "created" {
			record.State = "open"
		}
		if action == "claimed" {
			record.State, record.OwnerAgent = "in_flight", event.Agent
			record.LeaseUntil = milliseconds(event.Data, "lease_until")
		}
		if next := str(event.Data, "state"); next != "" {
			record.State = next
			if next == "open" || next == "done" {
				record.OwnerAgent, record.LeaseUntil = "", nil
			}
		}
	case "handoff":
		record.Status = action
		if action == "created" {
			record.Status, record.FromAgent, record.ToAgent = "waiting", event.Agent, str(event.Data, "to_agent")
			record.ContextMD = event.BodyMD
			record.attribute("context_md", event.Agent, event.BodyMD != "")
			record.ExpiresAt = milliseconds(event.Data, "expires_at")
		} else {
			record.RecipientAgent, record.ResultMD = event.Agent, event.BodyMD
			record.attribute("result_md", event.Agent, event.BodyMD != "")
		}
	case "handoff_policy":
		record.Senders, _ = stringList(event.Data["senders"])
	}
	if title, exists := event.Data["title"]; exists {
		record.Title, _ = title.(string)
		record.attribute("title", event.Agent, record.Title != "")
	}
	if refs, exists := event.Data["refs"]; exists {
		record.Refs = refs
		record.attribute("refs", event.Agent, refs != nil)
	}
	return o.saveRecord(record)
}

func (r *Record) attribute(field, agent string, present bool) {
	if !present {
		delete(r.Authors, field)
		return
	}
	if r.Authors == nil {
		r.Authors = map[string]string{}
	}
	r.Authors[field] = agent
}

func milliseconds(data map[string]any, key string) *time.Time {
	value := integer(data, key, 0)
	if value == 0 {
		return nil
	}
	at := time.UnixMilli(value).UTC()
	return &at
}

func expired(record Record, now time.Time) bool {
	return record.Status == "waiting" && record.ExpiresAt != nil && !record.ExpiresAt.After(now)
}

func (o operation) saveRecord(record Record) error {
	document, err := json.Marshal(record)
	if err != nil {
		return err
	}
	index := indexRecord(record)
	_, err = o.exec(`INSERT INTO qw_state_record (workspace, kind, id, seq, document, lane, recipient, sender, available_until)
		VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?)
		ON CONFLICT (workspace, kind, id) DO UPDATE SET seq = excluded.seq, document = excluded.document,
		lane = excluded.lane, recipient = excluded.recipient, sender = excluded.sender, available_until = excluded.available_until`,
		o.workspace, record.Kind, record.ID, record.SourceSeq, string(document), index.lane, index.recipient, index.sender, index.until)
	return err
}

func (o operation) record(kind, id string) (Record, error) {
	return scanRecord(o.row(`SELECT document FROM qw_state_record WHERE workspace = ? AND kind = ? AND id = ?`, o.workspace, kind, id))
}

func (o operation) requireRecord(kind, id string) (Record, error) {
	record, err := o.record(kind, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Record{}, problem(404, kind+" not found")
	}
	return record, err
}

func scanRecord(row scanner) (Record, error) {
	var record Record
	var document string
	if err := row.Scan(&document); err != nil {
		return record, err
	}
	if err := decodeDocument(document, &record); err != nil {
		return record, err
	}
	return record, nil
}

func (o operation) redact(id string) error {
	target, err := o.eventByID(id)
	if err != nil {
		return err
	}
	// Keep the facts replay needs, while erasing the contextual text and refs.
	remaining := map[string]any{}
	copyFields(remaining, target.Data, "supersedes", "version", "state", "lease_until", "to_agent", "expires_at", "senders")
	data, err := json.Marshal(remaining)
	if err != nil {
		return err
	}
	if _, err := o.exec(`UPDATE qw_state_event SET body_md = '', data = ?, redacted_at = ? WHERE workspace = ? AND id = ?`,
		string(data), o.now.UnixMilli(), o.workspace, id); err != nil {
		return err
	}
	if err := o.unindexEvent(target); err != nil {
		return err
	}
	if kind, _ := projectionKind(target.Kind); kind == "" {
		return nil
	}
	if _, err := o.exec(`DELETE FROM qw_state_record WHERE workspace = ?`, o.workspace); err != nil {
		return err
	}
	for next := int64(0); ; {
		page, err := o.events(next, 100)
		if err != nil {
			return err
		}
		for _, event := range page.Events {
			if err := o.project(event); err != nil {
				return err
			}
		}
		if !page.HasMore {
			return nil
		}
		next = page.Watermark
	}
}
