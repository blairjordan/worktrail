package state

import (
	"database/sql"
	"math"
)

const (
	currentDecision = "decision"
	openTask        = "task"
	waitingHandoff  = "waiting_handoff"
	acceptedHandoff = "accepted_handoff"
)

// recordIndex supplies query metadata from the projection in the same
// transaction where it changes. Closed records remain available by ID.
type recordIndex struct {
	lane      string
	recipient string
	sender    string
	until     int64
}

func indexRecord(record Record) recordIndex {
	switch record.Kind {
	case "decision":
		if record.Status != "superseded" {
			return recordIndex{lane: currentDecision}
		}
	case "task":
		if record.State != "done" {
			return recordIndex{lane: openTask}
		}
	case "handoff":
		switch record.Status {
		case "waiting":
			until := int64(math.MaxInt64)
			if record.ExpiresAt != nil {
				until = record.ExpiresAt.UnixMilli()
			}
			return recordIndex{lane: waitingHandoff, recipient: record.ToAgent, sender: record.FromAgent, until: until}
		case "accepted":
			return recordIndex{lane: acceptedHandoff, recipient: record.RecipientAgent}
		}
	}
	return recordIndex{}
}

func (s *Store) installRecordIndex(tx *sql.Tx) error {
	for _, statement := range []string{
		`ALTER TABLE qw_state_record ADD COLUMN lane TEXT`,
		`ALTER TABLE qw_state_record ADD COLUMN recipient TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE qw_state_record ADD COLUMN sender TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE qw_state_record ADD COLUMN available_until BIGINT NOT NULL DEFAULT 0`,
	} {
		if _, err := tx.Exec(statement); err != nil {
			return err
		}
	}
	const batchSize = 100
	workspace, kind, id := "", "", ""
	for {
		rows, err := tx.Query(s.bind(`SELECT document FROM qw_state_record WHERE (workspace, kind, id) > (?, ?, ?)
			ORDER BY workspace, kind, id LIMIT ?`), workspace, kind, id, batchSize)
		if err != nil {
			return err
		}
		records, err := readRecords(rows)
		if err != nil {
			return err
		}
		for _, record := range records {
			workspace, kind, id = record.Workspace, record.Kind, record.ID
			index := indexRecord(record)
			if index.lane == "" {
				continue
			}
			if _, err := tx.Exec(s.bind(`UPDATE qw_state_record SET lane = ?, recipient = ?, sender = ?, available_until = ?
				WHERE workspace = ? AND kind = ? AND id = ?`), index.lane, index.recipient, index.sender, index.until, workspace, kind, id); err != nil {
				return err
			}
		}
		if len(records) < batchSize {
			break
		}
	}
	for _, statement := range []string{
		`CREATE INDEX qw_state_record_current ON qw_state_record (workspace, lane, seq DESC, id, available_until) WHERE lane IS NOT NULL`,
		`CREATE INDEX qw_state_record_recipient ON qw_state_record (workspace, lane, recipient, seq DESC, id, available_until, sender) WHERE lane IS NOT NULL`,
		`DROP INDEX IF EXISTS qw_state_record_order`,
	} {
		if _, err := tx.Exec(statement); err != nil {
			return err
		}
	}
	return nil
}
