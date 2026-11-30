package state

import (
	"encoding/json"
	"math"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"
)

const maxCommandBytes = 64 << 10

// A headline is a label for glanceable displays, so it stays on one short line.
const maxHeadlineRunes = 40

type argument struct {
	name     string
	typeName string
	required bool
}

var arguments = map[string][]argument{
	"brief":           {{"limit", "int", false}, {"token_budget", "int", false}},
	"ack":             {{"seq", "int", true}},
	"event_detail":    {{"event_id", "id", false}, {"seq", "int", false}, {"offset", "int", false}},
	"events":          {{"after", "int", false}, {"limit", "int", false}},
	"search":          {{"query", "text", true}, {"limit", "int", false}, {"after", "int", false}},
	"decision":        {{"decision_id", "id", true}},
	"inbox":           {},
	"note":            {{"body_md", "text", true}, {"headline", "headline", false}},
	"message":         {{"body_md", "text", true}},
	"decide":          {{"decision_id", "id", false}, {"title", "text", true}, {"rationale", "text", true}, {"supersedes", "id", false}, {"status", "id", false}},
	"task_claim":      {{"task_id", "id", true}, {"version", "int", true}, {"lease_seconds", "int", false}},
	"task_update":     {{"task_id", "id", false}, {"version", "int", false}, {"title", "text", false}, {"state", "id", false}, {"refs", "json", false}},
	"handoff":         {{"handoff_id", "id", false}, {"to_agent", "id", false}, {"title", "text", true}, {"context_md", "text", true}, {"refs", "json", false}, {"expires_in_seconds", "int", false}},
	"handoff_respond": {{"handoff_id", "id", true}, {"status", "id", true}, {"result_md", "text", false}},
	"handoff_allow":   {{"senders", "senders", true}},
	"redact":          {{"event_id", "id", true}},
	"intent":          {{"intent_id", "id", false}, {"status", "id", true}, {"body_md", "text", false}, {"data", "json", false}},
}

func validateArguments(tool string, args map[string]any) error {
	allowed := map[string]argument{}
	for _, field := range arguments[tool] {
		allowed[field.name] = field
		if _, present := args[field.name]; field.required && !present {
			return problem(400, field.name+" is required")
		}
	}
	switch tool {
	case "brief", "ack", "events", "event_detail", "search", "decision", "inbox":
	default:
		allowed["id"] = argument{"id", "ulid", false}
	}
	for key, value := range args {
		field, present := allowed[key]
		if !present {
			return problem(400, "unknown operation argument")
		}
		if !validArg(field, value) {
			return problem(400, "invalid "+field.name)
		}
	}
	encoded, err := json.Marshal(args)
	if err != nil || len(encoded) > maxCommandBytes {
		return problem(400, "invalid or oversized arguments")
	}
	switch tool {
	case "brief", "ack", "events", "event_detail", "search", "decision", "inbox":
	default:
		for _, value := range args {
			if hasSecret(value) {
				return problem(400, "command contains a likely secret")
			}
		}
	}
	return nil
}

func validArg(field argument, value any) bool {
	switch field.typeName {
	case "int":
		_, ok := nonnegative(value)
		return ok
	case "id", "ulid", "text":
		text, ok := value.(string)
		if !ok || !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
			return false
		}
		switch field.typeName {
		case "id":
			return validIdentifier(text)
		case "ulid":
			id, err := ulid.ParseStrict(text)
			return err == nil && id.String() == text
		default:
			return (!field.required || strings.TrimSpace(text) != "") && (field.name != "title" || len(text) <= 512)
		}
	case "headline":
		text, ok := value.(string)
		return ok && validHeadline(text)
	case "json":
		switch value.(type) {
		case map[string]any, []any, []string:
			return true
		}
	case "senders":
		list, ok := stringList(value)
		if !ok || len(list) > 100 {
			return false
		}
		for _, sender := range list {
			if !validIdentifier(sender) {
				return false
			}
		}
		return true
	}
	return false
}

func validHeadline(value string) bool {
	if strings.TrimSpace(value) == "" || !utf8.ValidString(value) || utf8.RuneCountInString(value) > maxHeadlineRunes {
		return false
	}
	return !strings.ContainsFunc(value, unicode.IsControl)
}

func validIdentifier(value string) bool {
	if value == "" || len(value) > 128 || !utf8.ValidString(value) {
		return false
	}
	for _, character := range value {
		if !unicode.IsLetter(character) && !unicode.IsDigit(character) && !strings.ContainsRune("-_.@/:+", character) {
			return false
		}
	}
	return true
}

func str(args map[string]any, key string) string {
	value, _ := args[key].(string)
	return value
}

func integer(args map[string]any, key string, fallback int64) int64 {
	if value, ok := nonnegative(args[key]); ok {
		return value
	}
	return fallback
}

func nonnegative(value any) (int64, bool) {
	var parsed int64
	switch number := value.(type) {
	case int:
		parsed = int64(number)
	case int64:
		parsed = number
	case float64:
		if number < 0 || number >= float64(math.MaxInt64) || math.Trunc(number) != number || math.IsNaN(number) {
			return 0, false
		}
		parsed = int64(number)
	case json.Number:
		var err error
		parsed, err = number.Int64()
		if err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	return parsed, parsed >= 0
}

func stringList(value any) ([]string, bool) {
	switch list := value.(type) {
	case []string:
		return list, list != nil
	case []any:
		if list == nil {
			return nil, false
		}
		result := make([]string, 0, len(list))
		for _, member := range list {
			s, ok := member.(string)
			if !ok {
				return nil, false
			}
			result = append(result, s)
		}
		return result, true
	default:
		return nil, false
	}
}

var secretPattern = regexp.MustCompile(`(?i)-----BEGIN [A-Z ]*PRIVATE KEY-----|\b(?:cmn_|qw_|gh[pousr]_|github_pat_|sk-(?:proj-)?|xox[baprs]-)[A-Za-z0-9_-]{16,}|\b(?:AKIA|ASIA)[A-Z0-9]{16}\b|\bBearer\s+[A-Za-z0-9_.~+/-]{16,}|\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}|\b(?:password|secret|api[_ -]?key|access[_ -]?token)\s*[:=]\s*["']?[A-Za-z0-9_+/.~-]{12,}`)
var secretKey = regexp.MustCompile(`(?i)^(?:password|secret|api[_ -]?key|access[_ -]?token|refresh[_ -]?token|private[_ -]?key)$`)

func hasSecret(value any) bool {
	switch item := value.(type) {
	case string:
		return secretPattern.MatchString(item)
	case map[string]any:
		for key, attribute := range item {
			if secretPattern.MatchString(key) || (secretKey.MatchString(key) && len(str(item, key)) >= 8) || hasSecret(attribute) {
				return true
			}
		}
	case []any:
		for _, attribute := range item {
			if hasSecret(attribute) {
				return true
			}
		}
	case []string:
		for _, attribute := range item {
			if secretPattern.MatchString(attribute) {
				return true
			}
		}
	}
	return false
}
