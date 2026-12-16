// System One validation adapted from cpa-plugin-jev, copyright 2026 hzq001.
package gateway

import (
	"bytes"
	"encoding/json"
	"strings"
)

type question struct {
	Type         string          `json:"type"`
	Instructions json.RawMessage `json:"instructions"`
	Criteria     json.RawMessage `json:"criteria,omitempty"`
}

func readDecision(payload []byte) (map[string]json.RawMessage, string, bool) {
	// Retain the raw fields so rewriting the model does not round large numbers.
	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil {
		return nil, "", false
	}
	var model string
	var questions map[string]question
	if json.Unmarshal(fields["model"], &model) != nil || strings.TrimSpace(model) == "" ||
		nullOrMissing(fields["state"]) || json.Unmarshal(fields["questions"], &questions) != nil || len(questions) == 0 {
		return nil, "", false
	}
	if stream, ok := fields["stream"]; ok && !bytes.Equal(stream, []byte("false")) {
		return nil, "", false
	}
	for _, q := range questions {
		if !validInstructions(q.Instructions) {
			return nil, "", false
		}
		switch q.Type {
		case "noul":
		case "choice":
			var criteria map[string]json.RawMessage
			if json.Unmarshal(q.Criteria, &criteria) != nil || len(criteria) == 0 {
				return nil, "", false
			}
		case "score":
			var criteria []json.RawMessage
			if json.Unmarshal(q.Criteria, &criteria) != nil || len(criteria) < 2 {
				return nil, "", false
			}
		default:
			return nil, "", false
		}
	}
	return fields, model, true
}

func validInstructions(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return false
	}
	switch raw[0] {
	case '"':
		var text string
		return json.Unmarshal(raw, &text) == nil && strings.TrimSpace(text) != ""
	case '{':
		// Leave interpretation of structured inputs to the upstream.
		var fields map[string]json.RawMessage
		return json.Unmarshal(raw, &fields) == nil && len(fields) != 0
	default:
		return false
	}
}

func nullOrMissing(value json.RawMessage) bool {
	return len(value) == 0 || bytes.Equal(bytes.TrimSpace(value), []byte("null"))
}
