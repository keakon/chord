package tui

import (
	"encoding/json"
	"strings"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tui/markdownutil"
)

type typedCheckpointDisplayState struct {
	Completed         []string `json:"completed"`
	Decisions         []string `json:"decisions"`
	CarriedDecisions  []string `json:"carried_decisions"`
	OpenIssues        []string `json:"open_issues"`
	CarriedOpenIssues []string `json:"carried_open_issues"`
}

// wrapCompactionTypedStateForDisplay renders the machine-carryable checkpoint
// state as readable fields and lists. The rewrite is display-only; persisted
// checkpoint content remains the authoritative carry format, and the copy
// action still yields the verbatim payload.
//
// The rewrite is deliberately narrow: it needs the heading on its own column-0
// line followed by a bullet whose value is a complete JSON document, so prose
// that merely quotes the heading is left untouched. A payload that parses as
// JSON but cannot be projected (not a JSON object, or a field of the wrong
// shape) keeps its fenced JSON block, because no structured form exists to
// read.
func wrapCompactionTypedStateForDisplay(body string) string {
	if !strings.Contains(body, message.CompactionTypedStateHeading) {
		return body
	}
	lines := strings.Split(body, "\n")
	out := make([]string, 0, len(lines)+2)
	var open markdownutil.Fence
	inFence := false
	changed := false
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		out = append(out, line)
		if inFence {
			if markdownutil.IsFenceClose(line, open) {
				inFence = false
			}
			continue
		}
		if fence, ok := markdownutil.ParseFenceLine(line); ok {
			open, inFence = fence, true
			continue
		}
		if line != message.CompactionTypedStateHeading {
			continue
		}
		payload := i + 1
		for payload < len(lines) && strings.TrimSpace(lines[payload]) == "" {
			payload++
		}
		if payload >= len(lines) {
			continue
		}
		value, ok := strings.CutPrefix(lines[payload], "- ")
		value = strings.TrimSpace(value)
		if !ok || !json.Valid([]byte(value)) {
			continue
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal([]byte(value), &object); err != nil || object == nil {
			out = append(out, lines[i+1:payload]...)
			out = append(out, "```json", value, "```")
			i = payload
			changed = true
			continue
		}
		var state typedCheckpointDisplayState
		if err := json.Unmarshal([]byte(value), &state); err != nil {
			out = append(out, lines[i+1:payload]...)
			out = append(out, "```json", value, "```")
			i = payload
			changed = true
			continue
		}
		out = append(out, lines[i+1:payload]...)
		out = append(out, renderTypedCheckpointDisplay(state)...)
		i = payload
		changed = true
	}
	if !changed {
		return body
	}
	return strings.Join(out, "\n")
}

func renderTypedCheckpointDisplay(state typedCheckpointDisplayState) []string {
	var lines []string
	appendList := func(heading string, items []string, emptyLabel string) {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, "### "+heading)
		if len(items) == 0 {
			lines = append(lines, "- "+emptyLabel)
			return
		}
		for _, item := range items {
			lines = append(lines, "- "+typedCheckpointDisplayValue(item))
		}
	}
	appendList("Completed", state.Completed, "None recorded")
	appendList("Decisions", state.Decisions, "None recorded")
	appendList("Carried Decisions", state.CarriedDecisions, "None carried")
	appendList("Open Issues", state.OpenIssues, "None recorded")
	appendList("Carried Open Issues", state.CarriedOpenIssues, "None carried")
	return lines
}

func typedCheckpointDisplayValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "(not recorded)"
	}
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	value = strings.Join(strings.Split(value, "\n"), " ⏎ ")
	var escaped strings.Builder
	for _, r := range value {
		if strings.ContainsRune("\\`*_{}[]()#+-.!|>~<&", r) {
			escaped.WriteByte('\\')
		}
		escaped.WriteRune(r)
	}
	return escaped.String()
}
