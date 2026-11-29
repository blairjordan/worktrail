package state

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
)

// Tools lists the workspace grant scope required for each operation. The caller
// must check the grant and supply the authenticated workspace and agent IDs.
var Tools = map[string]string{
	"brief": "state:read", "ack": "state:read", "decision": "state:read", "events": "state:read", "event_detail": "state:read", "search": "state:read",
	"report_progress": "state:write", "note": "state:write", "decide": "state:write", "task_claim": "state:write", "task_update": "state:write",
	"intent": "state:write", "message": "state:write", "redact": "admin",
	"handoff": "handoff:send", "inbox": "handoff:receive", "handoff_respond": "handoff:receive", "handoff_allow": "handoff:receive",
}

// Error is safe to expose to clients. CAS conflicts can include the current task.
type Error struct {
	StatusCode int     `json:"status"`
	Message    string  `json:"message"`
	Current    *Record `json:"current,omitempty"`
}

func (e *Error) Error() string { return e.Message }

// Status maps state errors to HTTP status codes.
func Status(err error) int {
	if err == nil {
		return 200
	}
	var public *Error
	if errors.As(err, &public) {
		return public.StatusCode
	}
	return 500
}

func problem(code int, message string) error { return &Error{StatusCode: code, Message: message} }

// Event is attributable workspace data. Event documents never grant authority.
type Event struct {
	Seq        int64          `json:"seq"`
	ID         string         `json:"id"`
	Workspace  string         `json:"workspace"`
	Agent      string         `json:"agent"`
	Kind       string         `json:"kind"`
	SubjectID  string         `json:"subject_id"`
	BodyMD     string         `json:"body_md"`
	Data       map[string]any `json:"data"`
	CreatedAt  time.Time      `json:"created_at"`
	RedactedAt *time.Time     `json:"redacted_at,omitempty"`
	Truncated  bool           `json:"truncated,omitempty"`
}

// Store owns sequence allocation and all workspace state projections.
type Store struct {
	db      *sql.DB
	dialect string
	now     func() time.Time
	subsMu  sync.Mutex
	subs    map[string]map[chan struct{}]struct{}
}

func New(db *sql.DB, dialect string) (*Store, error) {
	if dialect != "sqlite" && dialect != "postgres" {
		return nil, fmt.Errorf("unsupported state SQL dialect %q", dialect)
	}
	s := &Store{db: db, dialect: dialect, now: time.Now, subs: map[string]map[chan struct{}]struct{}{}}
	if err := s.migrate(); err != nil {
		return nil, fmt.Errorf("migrate workspace state: %w", err)
	}
	return s, nil
}

var migrations = []string{
	`CREATE TABLE IF NOT EXISTS qw_state_schema (feature TEXT PRIMARY KEY)`,
	`CREATE TABLE IF NOT EXISTS qw_state_workspace (workspace TEXT PRIMARY KEY, seq BIGINT NOT NULL DEFAULT 0)`,
	`CREATE TABLE IF NOT EXISTS qw_state_event (
		workspace TEXT NOT NULL, seq BIGINT NOT NULL, id TEXT NOT NULL, agent TEXT NOT NULL,
		kind TEXT NOT NULL, subject_id TEXT NOT NULL, body_md TEXT NOT NULL, data TEXT NOT NULL,
		created_at BIGINT NOT NULL, redacted_at BIGINT, fingerprint TEXT NOT NULL,
		PRIMARY KEY (workspace, seq), UNIQUE (workspace, id)
	)`,
	`CREATE INDEX IF NOT EXISTS qw_state_latest_note ON qw_state_event (workspace, seq DESC) WHERE kind = 'note' AND redacted_at IS NULL`,
	`CREATE TABLE IF NOT EXISTS qw_state_record (
		workspace TEXT NOT NULL, kind TEXT NOT NULL, id TEXT NOT NULL, seq BIGINT NOT NULL, document TEXT NOT NULL,
		PRIMARY KEY (workspace, kind, id)
	)`,
	`CREATE TABLE IF NOT EXISTS qw_state_cursor (
		workspace TEXT NOT NULL, agent TEXT NOT NULL, last_seen BIGINT NOT NULL, last_ack BIGINT NOT NULL, last_brief BIGINT NOT NULL,
		PRIMARY KEY (workspace, agent)
	)`,
}

func (s *Store) bind(query string) string {
	if s.dialect != "postgres" {
		return query
	}
	var result strings.Builder
	parameter := 1
	for _, character := range query {
		if character == '?' {
			fmt.Fprintf(&result, "$%d", parameter)
			parameter++
		} else {
			result.WriteRune(character)
		}
	}
	return result.String()
}

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type operation struct {
	s         *Store
	tx        *sql.Tx
	ctx       context.Context
	reader    queryer
	workspace string
	agent     string
	now       time.Time
	args      map[string]any
	appended  bool
}

func (o operation) exec(query string, args ...any) (sql.Result, error) {
	return o.tx.ExecContext(o.ctx, o.s.bind(query), args...)
}

func (o operation) row(query string, args ...any) *sql.Row {
	return o.reader.QueryRowContext(o.ctx, o.s.bind(query), args...)
}

func (o operation) query(query string, args ...any) (*sql.Rows, error) {
	return o.reader.QueryContext(o.ctx, o.s.bind(query), args...)
}

// Call executes one operation for an authenticated workspace grant. Workspace
// and agent identity must come from the grant, never from args.
func (s *Store) Call(ctx context.Context, workspace, agent, tool string, args map[string]any) (any, error) {
	if !validIdentifier(workspace) || !validIdentifier(agent) {
		return nil, problem(400, "valid workspace and agent are required")
	}
	if _, exists := Tools[tool]; !exists {
		return nil, problem(404, "unknown state operation")
	}
	// Both names must validate and fingerprint exactly like existing note events.
	if tool == "report_progress" {
		tool = "note"
	}
	if err := validateArguments(tool, args); err != nil {
		return nil, err
	}
	o := operation{s: s, ctx: ctx, workspace: workspace, agent: agent, args: args, reader: s.db}
	switch tool {
	case "decision":
		return o.requireRecord("decision", str(args, "decision_id"))
	case "events":
		return o.events(integer(args, "after", 0), pageLimit(args))
	case "event_detail":
		return o.eventDetail()
	case "search":
		return o.search()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin state operation: %w", err)
	}
	defer tx.Rollback()
	o.tx, o.reader = tx, tx
	if err := o.lock(); err != nil {
		return nil, fmt.Errorf("lock workspace state: %w", err)
	}
	o.now = s.now().UTC().Truncate(time.Millisecond)
	var result any
	switch tool {
	case "brief":
		result, err = o.brief()
	case "ack":
		result, err = o.ack()
	case "inbox":
		result, err = o.inbox()
	default:
		result, err = o.append(tool)
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit state operation: %w", err)
	}
	if o.appended {
		s.publish(workspace)
	}
	return result, nil
}

func (o operation) lock() error {
	if _, err := o.exec(`INSERT INTO qw_state_workspace (workspace) VALUES (?) ON CONFLICT (workspace) DO NOTHING`, o.workspace); err != nil {
		return err
	}
	// UPDATE locks the workspace row in Postgres and takes SQLite's writer lock.
	_, err := o.exec(`UPDATE qw_state_workspace SET seq = seq WHERE workspace = ?`, o.workspace)
	return err
}

func (o *operation) append(tool string) (Event, error) {
	id := str(o.args, "id")
	if id == "" {
		generated, err := ulid.New(ulid.Timestamp(o.now), rand.Reader)
		if err != nil {
			return Event{}, err
		}
		id = generated.String()
	}
	payload := make(map[string]any)
	for key, value := range o.args {
		if key != "id" {
			payload[key] = value
		}
	}
	canonical, err := json.Marshal([]any{tool, o.agent, payload})
	if err != nil {
		return Event{}, problem(400, "invalid JSON command")
	}
	digest := sha256.Sum256(canonical)
	fingerprint := hex.EncodeToString(digest[:])
	var storedFingerprint string
	existing, err := scanEvent(o.row(`SELECT `+eventColumns+`, fingerprint FROM qw_state_event WHERE workspace = ? AND id = ?`, o.workspace, id), &storedFingerprint)
	switch {
	case err == nil && storedFingerprint != fingerprint:
		return Event{}, problem(409, "event ID was already used for a different command")
	case err == nil:
		return existing, nil
	case !errors.Is(err, sql.ErrNoRows):
		return Event{}, err
	}
	event := Event{ID: id, Workspace: o.workspace, Agent: o.agent, CreatedAt: o.now, Data: map[string]any{}}
	if err := o.prepare(tool, &event); err != nil {
		return Event{}, err
	}
	if err := o.row(`UPDATE qw_state_workspace SET seq = seq + 1 WHERE workspace = ? RETURNING seq`, o.workspace).Scan(&event.Seq); err != nil {
		return Event{}, err
	}
	data, err := json.Marshal(event.Data)
	if err != nil {
		return Event{}, err
	}
	if err := decodeDocument(string(data), &event.Data); err != nil {
		return Event{}, err
	}
	if _, err := o.exec(`INSERT INTO qw_state_event (`+eventColumns+`, fingerprint) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		event.Seq, event.ID, event.Workspace, event.Agent, event.Kind, event.SubjectID, event.BodyMD, string(data), event.CreatedAt.UnixMilli(), nil, fingerprint); err != nil {
		return Event{}, err
	}
	if err := o.s.indexEvent(o.tx, event); err != nil {
		return Event{}, err
	}
	if event.Kind == "event.redacted" {
		err = o.redact(event.SubjectID)
	} else {
		err = o.project(event)
	}
	o.appended = err == nil
	return event, err
}

const eventColumns = `seq, id, workspace, agent, kind, subject_id, body_md, data, created_at, redacted_at`

type scanner interface{ Scan(...any) error }

func scanEvent(row scanner, extra ...any) (Event, error) {
	var e Event
	var data string
	var created int64
	var redacted sql.NullInt64
	columns := []any{&e.Seq, &e.ID, &e.Workspace, &e.Agent, &e.Kind, &e.SubjectID, &e.BodyMD, &data, &created, &redacted}
	if err := row.Scan(append(columns, extra...)...); err != nil {
		return Event{}, err
	}
	if err := decodeDocument(data, &e.Data); err != nil {
		return Event{}, err
	}
	e.CreatedAt = time.UnixMilli(created).UTC()
	if redacted.Valid {
		at := time.UnixMilli(redacted.Int64).UTC()
		e.RedactedAt = &at
	}
	return e, nil
}

func decodeDocument(payload string, destination any) error {
	decoder := json.NewDecoder(strings.NewReader(payload))
	decoder.UseNumber()
	return decoder.Decode(destination)
}
