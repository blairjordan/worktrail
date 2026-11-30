package state

import (
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
)

func (o operation) prepare(tool string, event *Event) error {
	switch tool {
	case "note", "message":
		event.Kind, event.SubjectID, event.BodyMD = tool, event.ID, str(o.args, "body_md")
		if headline := strings.TrimSpace(str(o.args, "headline")); headline != "" {
			event.Data["headline"] = headline
		}
	case "decide":
		return o.prepareDecision(event)
	case "task_claim", "task_update":
		return o.prepareTask(tool, event)
	case "handoff":
		return o.prepareHandoff(event)
	case "handoff_respond":
		return o.prepareResponse(event)
	case "handoff_allow":
		senders, _ := stringList(o.args["senders"])
		event.Kind, event.SubjectID = "handoff.allow", o.agent
		event.Data["senders"] = senders
	case "redact":
		event.Kind, event.SubjectID = "event.redacted", str(o.args, "event_id")
		target, err := o.eventByID(event.SubjectID)
		if err != nil {
			return err
		}
		if target.Kind == "event.redacted" || target.RedactedAt != nil {
			return problem(409, "event cannot be redacted again")
		}
	case "intent":
		status := str(o.args, "status")
		if !intentStatus.MatchString(status) {
			return problem(400, "invalid intent status")
		}
		event.Kind, event.SubjectID, event.BodyMD = "intent."+status, o.subject("intent_id", event.ID), str(o.args, "body_md")
		copyFields(event.Data, o.args, "data")
	}
	return nil
}

var intentStatus = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

func (o operation) subject(key, fallback string) string {
	if subject := str(o.args, key); subject != "" {
		return subject
	}
	return fallback
}

func (o operation) prepareDecision(event *Event) error {
	event.SubjectID = o.subject("decision_id", event.ID)
	if err := o.ensureNew("decision", event.SubjectID); err != nil {
		return err
	}
	status := o.subject("status", "accepted")
	if status != "proposed" && status != "accepted" {
		return problem(400, "decision status must be proposed or accepted")
	}
	if previousID := str(o.args, "supersedes"); previousID != "" {
		previous, err := o.requireRecord("decision", previousID)
		if err != nil {
			return err
		}
		if previous.Status == "superseded" || status == "proposed" {
			return problem(409, "an accepted decision can supersede a current decision once")
		}
		event.Data["supersedes"] = previousID
	}
	event.Kind, event.BodyMD = "decision."+status, str(o.args, "rationale")
	event.Data["title"] = str(o.args, "title")
	return nil
}

func (o operation) prepareTask(tool string, event *Event) error {
	event.SubjectID = o.subject("task_id", event.ID)
	version := integer(o.args, "version", 0)
	if tool == "task_update" && version == 0 {
		if err := o.ensureNew("task", event.SubjectID); err != nil {
			return err
		}
		if strings.TrimSpace(str(o.args, "title")) == "" {
			return problem(400, "title is required for a new task")
		}
		event.Kind = "task.created"
		event.Data["version"] = int64(1)
		return o.taskFields(event, false)
	}
	current, err := o.requireRecord("task", event.SubjectID)
	if err != nil {
		return err
	}
	if current.Version != version {
		return o.taskConflict(current, "task version changed")
	}
	activeLease := current.LeaseUntil != nil && current.LeaseUntil.After(o.now)
	if activeLease && current.OwnerAgent != o.agent {
		return o.taskConflict(current, "task has an active lease")
	}
	event.Data["version"] = version + 1
	if tool == "task_claim" {
		if current.State == "done" {
			return o.taskConflict(current, "completed task cannot be claimed")
		}
		seconds := integer(o.args, "lease_seconds", 7200)
		if seconds < 1 || seconds > 604800 {
			return problem(400, "lease_seconds must be between 1 and 604800")
		}
		event.Kind = "task.claimed"
		event.Data["lease_until"] = o.now.Add(time.Duration(seconds) * time.Second).UnixMilli()
		return nil
	}
	if current.OwnerAgent != "" && !activeLease {
		return o.taskConflict(current, "task lease expired and must be claimed again")
	}
	event.Kind = "task.updated"
	return o.taskFields(event, activeLease)
}

func (o operation) taskFields(event *Event, activeLease bool) error {
	state := str(o.args, "state")
	switch state {
	case "", "open", "blocked", "done":
	case "in_flight":
		if !activeLease {
			return problem(409, "task must be claimed to move in flight")
		}
	default:
		return problem(400, "invalid task state")
	}
	fields := len(event.Data)
	copyFields(event.Data, o.args, "title", "state", "refs")
	if event.Kind == "task.updated" && len(event.Data) == fields {
		return problem(400, "at least one task field is required")
	}
	return nil
}

func (o operation) taskConflict(current Record, message string) error {
	return &Error{StatusCode: 409, Message: message, Current: &current}
}

func (o operation) prepareHandoff(event *Event) error {
	event.SubjectID = o.subject("handoff_id", event.ID)
	if err := o.ensureNew("handoff", event.SubjectID); err != nil {
		return err
	}
	toAgent := o.subject("to_agent", "any")
	if toAgent != "any" {
		allowed, err := o.handoffAllowed(o.agent, toAgent)
		if err != nil {
			return err
		}
		if !allowed {
			return problem(403, "recipient does not accept handoffs from this agent")
		}
	}
	seconds := integer(o.args, "expires_in_seconds", 604800)
	if seconds < 1 || seconds > 2592000 {
		return problem(400, "expires_in_seconds must be between 1 and 2592000")
	}
	event.Kind, event.BodyMD = "handoff.created", str(o.args, "context_md")
	event.Data["to_agent"] = toAgent
	event.Data["expires_at"] = o.now.Add(time.Duration(seconds) * time.Second).UnixMilli()
	copyFields(event.Data, o.args, "title", "refs")
	return nil
}

func (o operation) prepareResponse(event *Event) error {
	event.SubjectID = str(o.args, "handoff_id")
	current, err := o.requireRecord("handoff", event.SubjectID)
	if err != nil {
		return err
	}
	if current.ToAgent != "any" && current.ToAgent != o.agent || current.ToAgent == "any" && current.FromAgent == o.agent {
		return problem(403, "handoff is for another agent")
	}
	allowed, err := o.handoffAllowed(current.FromAgent, o.agent)
	if err != nil {
		return err
	}
	if !allowed && current.Status == "waiting" {
		return problem(403, "handoff sender is not allowed")
	}
	status := str(o.args, "status")
	switch status {
	case "accepted", "declined":
		if current.Status != "waiting" || expired(current, o.now) {
			return problem(409, "handoff is no longer waiting")
		}
	case "done":
		if current.Status != "accepted" || current.RecipientAgent != o.agent {
			return problem(409, "handoff must be accepted by this agent before completion")
		}
	default:
		return problem(400, "invalid handoff response")
	}
	event.Kind, event.BodyMD = "handoff."+status, str(o.args, "result_md")
	return nil
}

func (o operation) handoffAllowed(sender, recipient string) (bool, error) {
	policy, err := o.record("handoff_policy", recipient)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return slices.Contains(policy.Senders, sender), nil
}

func (o operation) ensureNew(kind, id string) error {
	_, err := o.record(kind, id)
	if err == nil {
		return problem(409, kind+" already exists")
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

func (o operation) eventByID(id string) (Event, error) {
	event, err := scanEvent(o.row(`SELECT `+eventColumns+` FROM qw_state_event WHERE workspace = ? AND id = ?`, o.workspace, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Event{}, problem(404, "event not found")
	}
	return event, err
}

func copyFields(target, source map[string]any, keys ...string) {
	for _, key := range keys {
		if value, exists := source[key]; exists {
			target[key] = value
		}
	}
}
