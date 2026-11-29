package state

import (
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode"
)

// migrate installs schema features and backfills their indexes atomically.
func (s *Store) migrate() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.dialect == "postgres" {
		// Serialize schema installation across servers sharing this database.
		if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(193720817, 1)`); err != nil {
			return err
		}
	}
	for _, migration := range migrations {
		if _, err := tx.Exec(migration); err != nil {
			return err
		}
	}
	for _, feature := range []struct {
		name    string
		install func(*sql.Tx) error
	}{
		{"keyword_search_v1", s.installSearch},
		{"active_projection_v1", s.installRecordIndex},
	} {
		marker, err := tx.Exec(s.bind(`INSERT INTO qw_state_schema (feature) VALUES (?) ON CONFLICT (feature) DO NOTHING`), feature.name)
		if err != nil {
			return err
		}
		installed, err := marker.RowsAffected()
		if err != nil {
			return err
		}
		if installed != 0 {
			if err := feature.install(tx); err != nil {
				return fmt.Errorf("install %s: %w", feature.name, err)
			}
		}
	}
	return tx.Commit()
}

func (s *Store) installSearch(tx *sql.Tx) error {
	if s.dialect == "sqlite" {
		if _, err := tx.Exec(`CREATE VIRTUAL TABLE qw_state_search USING fts5(workspace, seq UNINDEXED, document)`); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(`CREATE TABLE qw_state_search (
			workspace TEXT NOT NULL, seq BIGINT NOT NULL, document TSVECTOR NOT NULL,
			PRIMARY KEY (workspace, seq)
		)`); err != nil {
			return err
		}
		if _, err := tx.Exec(`LOCK TABLE qw_state_event IN SHARE MODE`); err != nil {
			return err
		}
	}
	const backfillBatch = 100
	workspace, seq := "", int64(0)
	for {
		rows, err := tx.Query(s.bind(`SELECT `+eventColumns+` FROM qw_state_event
			WHERE redacted_at IS NULL AND (workspace, seq) > (?, ?) ORDER BY workspace, seq LIMIT ?`), workspace, seq, backfillBatch)
		if err != nil {
			return err
		}
		page, err := readEventPage(rows, seq, backfillBatch)
		if err != nil {
			return err
		}
		for _, event := range page.Events {
			if err := s.indexEvent(tx, event); err != nil {
				return err
			}
			workspace, seq = event.Workspace, event.Seq
		}
		if len(page.Events) < backfillBatch {
			break
		}
	}
	if s.dialect == "postgres" {
		_, err := tx.Exec(`CREATE INDEX qw_state_search_document ON qw_state_search USING GIN (document)`)
		return err
	}
	return nil
}

func (s *Store) indexEvent(tx *sql.Tx, event Event) error {
	var text strings.Builder
	text.WriteString(event.SubjectID)
	text.WriteByte(' ')
	text.WriteString(event.BodyMD)
	appendSearchText(&text, event.Data)
	document := strings.Join(searchWords(text.String()), " ")
	if s.dialect == "sqlite" {
		_, err := tx.Exec(`INSERT INTO qw_state_search (workspace, seq, document) VALUES (?, ?, ?)`,
			workspaceToken(event.Workspace), event.Seq, document)
		return err
	}
	_, err := tx.Exec(`INSERT INTO qw_state_search (workspace, seq, document)
		VALUES ($1, $2, to_tsvector('pg_catalog.simple', $3))`, event.Workspace, event.Seq, document)
	return err
}

func appendSearchText(text *strings.Builder, value any) {
	switch value := value.(type) {
	case string:
		text.WriteByte(' ')
		text.WriteString(value)
	case []any:
		for _, item := range value {
			appendSearchText(text, item)
		}
	case map[string]any:
		for _, item := range value {
			appendSearchText(text, item)
		}
	}
}

func workspaceMatch(workspace string) string {
	return `workspace : "` + workspaceToken(workspace) + `"`
}

// Encode the ID as one token so the FTS query can filter by the exact workspace
// independently of punctuation, tokenizer case-folding and rowid changes.
func workspaceToken(workspace string) string {
	return "w" + hex.EncodeToString([]byte(workspace))
}

func searchWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r)
	})
}

func (o operation) unindexEvent(target Event) error {
	if o.s.dialect == "sqlite" {
		const remove = `DELETE FROM qw_state_search WHERE qw_state_search MATCH ? AND seq = ?`
		workspace := workspaceMatch(o.workspace)
		// Every indexed document starts with its subject. Usually the exact
		// subject limits the lookup to one event or a short lifecycle, instead
		// of enumerating the workspace posting list under the writer lock.
		if subject := strings.Join(searchWords(target.SubjectID), " "); subject != "" {
			result, err := o.exec(remove, workspace+` AND document : "`+subject+`"`, target.Seq)
			if err != nil {
				return err
			}
			removed, err := result.RowsAffected()
			if err != nil || removed > 0 {
				return err
			}
		}
		// A punctuation-only or unsupported Unicode subject may have no
		// searchable terms in SQLite. Always remove by sequence in that case.
		_, err := o.exec(remove, workspace, target.Seq)
		return err
	}
	_, err := o.exec(`DELETE FROM qw_state_search WHERE workspace = ? AND seq = ?`, o.workspace, target.Seq)
	return err
}

func (o operation) search() (EventPage, error) {
	query := str(o.args, "query")
	if len(query) > 4096 {
		return EventPage{}, problem(400, "search query exceeds 4096 bytes")
	}
	terms := searchWords(query)
	if len(terms) == 0 {
		return EventPage{Events: []Event{}}, nil
	}
	if len(terms) > 64 {
		return EventPage{}, problem(400, "search query exceeds 64 keywords")
	}
	after := integer(o.args, "after", 0)
	limit := pageLimit(o.args)
	_, explicitLimit := o.args["limit"]
	if !explicitLimit {
		limit = startupBriefLimit
	}
	var rows *sql.Rows
	var err error
	if o.s.dialect == "sqlite" {
		for i, term := range terms {
			terms[i] = `"` + term + `"*`
		}
		match := workspaceMatch(o.workspace) + " AND document : (" + strings.Join(terms, " AND ") + ")"
		rows, err = o.query(`SELECT `+eventColumns+` FROM qw_state_event WHERE workspace = ? AND seq > ? AND redacted_at IS NULL
			AND seq IN (SELECT seq FROM qw_state_search WHERE qw_state_search MATCH ?) ORDER BY seq LIMIT ?`,
			o.workspace, after, match, limit+1)
	} else {
		for i, term := range terms {
			terms[i] = `'` + term + `':*`
		}
		rows, err = o.query(`SELECT `+eventColumns+` FROM qw_state_event WHERE workspace = ? AND seq > ? AND redacted_at IS NULL
			AND seq IN (SELECT seq FROM qw_state_search WHERE workspace = ? AND document @@ to_tsquery('pg_catalog.simple', ?))
			ORDER BY seq LIMIT ?`, o.workspace, after, o.workspace, strings.Join(terms, " & "), limit+1)
	}
	if err != nil {
		return EventPage{}, err
	}
	page, err := readEventPage(rows, after, limit)
	if err != nil || explicitLimit {
		return page, err
	}
	result := EventPage{Events: []Event{}, Watermark: after, HasMore: page.HasMore}
	remaining := startupBriefBytes - jsonSize(result) - 32
	for _, event := range page.Events {
		event = summarizeEvent(event)
		size := jsonSize(event) + 1
		if size > remaining {
			result.HasMore = true
			break
		}
		result.Events = append(result.Events, event)
		result.Watermark = event.Seq
		remaining -= size
	}
	return result, nil
}
