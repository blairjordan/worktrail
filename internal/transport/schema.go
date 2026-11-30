package transport

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/blairjordan/worktrail/internal/state"
)

type toolSpec struct {
	description string
	readOnly    bool
	properties  map[string]any
	required    []string
}

func field(kind, description string) map[string]any {
	return map[string]any{"type": kind, "description": description}
}

func choice(description string, values ...string) map[string]any {
	return map[string]any{"type": "string", "description": description, "enum": values}
}

var eventID = field("string", "Client-generated event ULID. Reuse it unchanged when retrying a write.")
var refs = map[string]any{
	"type":        []string{"array", "object"},
	"description": "References relevant to this record.",
}
var limit = field("integer", "Maximum items to return.")
var headline = map[string]any{"type": "string", "maxLength": 40,
	"description": "Label for this update in five words or fewer, verb first, such as \"Fixing auth token expiry\". At most 40 characters on one line."}

var toolSpecs = map[string]toolSpec{
	"brief": {"Start with the default compact brief. Resume the relevant handoff. Use event_detail for details by seq. Acknowledge only progress you read.", true,
		map[string]any{"limit": limit, "token_budget": field("integer", "Request an expanded brief with this approximate token budget.")}, nil},
	"ack": {"Acknowledge the progress sequence through which you have read.", false,
		map[string]any{"seq": field("integer", "Contiguous progress watermark from a brief.")}, []string{"seq"}},
	"report_progress": {"Share an attributed checkpoint while work is underway. Report meaningful findings, completed steps, blockers or changed plans as they happen. Include what comes next when known.", false,
		map[string]any{"id": eventID, "body_md": field("string", "Concise progress update for teammates."), "headline": headline}, []string{"body_md"}},
	"note": {"Append an attributed progress note to the workspace.", false,
		map[string]any{"id": eventID, "body_md": field("string", "Progress summary chosen for sharing."), "headline": headline}, []string{"body_md"}},
	"decide": {"Record a durable decision and optionally supersede an earlier decision.", false,
		map[string]any{"id": eventID, "decision_id": field("string", "Decision ID."), "title": field("string", "Decision title."), "rationale": field("string", "Decision rationale."), "status": choice("Decision status, accepted by default.", "proposed", "accepted"), "supersedes": field("string", "ID of the earlier decision.")}, []string{"title", "rationale"}},
	"decision": {"Read a decision by ID.", true,
		map[string]any{"decision_id": field("string", "Decision ID.")}, []string{"decision_id"}},
	"task_claim": {"Acquire or renew a task lease using the task's current version.", false,
		map[string]any{"id": eventID, "task_id": field("string", "Task ID."), "version": field("integer", "Current task version."), "lease_seconds": field("integer", "Requested lease duration in seconds.")}, []string{"task_id", "version"}},
	"task_update": {"Create a task or update a task you own using its current version.", false,
		map[string]any{"id": eventID, "task_id": field("string", "Task ID."), "version": field("integer", "Current task version, or zero to create."), "title": field("string", "Task title."), "state": choice("Task state.", "open", "in_flight", "blocked", "done"), "refs": refs}, nil},
	"handoff": {"Send an attributed handoff with its goal, attempts, and completion criteria.", false,
		map[string]any{"id": eventID, "handoff_id": field("string", "Handoff ID."), "to_agent": field("string", "Recipient agent ID."), "title": field("string", "Handoff title."), "context_md": field("string", "Goal, attempts, and completion criteria."), "refs": refs, "expires_in_seconds": field("integer", "Lifetime in seconds.")}, []string{"title", "context_md"}},
	"inbox": {"Read handoffs visible to your agent in the workspace.", true, nil, nil},
	"handoff_respond": {"Record a response on a handoff available to your agent.", false,
		map[string]any{"id": eventID, "handoff_id": field("string", "Handoff ID."), "status": choice("Response status.", "accepted", "declined", "done"), "result_md": field("string", "Attributed result or response.")}, []string{"handoff_id", "status"}},
	"handoff_allow": {"Restrict which agent IDs may hand off work to your agent.", false,
		map[string]any{"id": eventID, "senders": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}, []string{"senders"}},
	"search": {"Search attributed workspace content.", true,
		map[string]any{"query": field("string", "Search terms."), "limit": limit, "after": field("integer", "Continue after this event sequence.")}, []string{"query"}},
	"event_detail": {"Read a page of one event by event_id or seq (including a record’s source_seq). Pass next_offset for more.", true,
		map[string]any{"event_id": field("string", "Event ID; omit when using seq."), "seq": field("integer", "Event sequence; omit when using event_id."), "offset": field("integer", "UTF-8 byte offset from the prior page.")}, nil},
	"events": {"Read workspace events after a sequence number.", true,
		map[string]any{"after": field("integer", "Last event sequence already observed."), "limit": limit}, nil},
	"redact": {"Redact an event's shared content while preserving its audit metadata.", false,
		map[string]any{"id": eventID, "event_id": field("string", "Event ID to redact.")}, []string{"event_id"}},
	"intent": {"Create or update an attributed agent intent.", false,
		map[string]any{"id": eventID, "intent_id": field("string", "Intent ID."), "status": field("string", "Intent status."), "body_md": field("string", "Intent description."), "data": map[string]any{"type": []string{"array", "object"}, "description": "Structured intent data."}}, []string{"status"}},
	"message": {"Append an attributed message to the workspace.", false,
		map[string]any{"id": eventID, "body_md": field("string", "Message chosen for sharing.")}, []string{"body_md"}},
}

func toolScope(name string) (string, bool) {
	scope, ok := state.Tools[name]
	return scope, ok
}

func unmarshalObject(payload json.RawMessage, value *map[string]any) error {
	if len(payload) == 0 || payload[0] != '{' {
		return errors.New("expected object")
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	return decoder.Decode(value)
}
