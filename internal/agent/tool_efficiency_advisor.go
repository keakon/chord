package agent

import (
	"encoding/json"
	"strings"

	"github.com/keakon/chord/internal/agent/requesttrim"
	"github.com/keakon/chord/internal/agent/toolefficiency"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/toolname"
	"github.com/keakon/chord/internal/tools"
)

// efficiencyNoteForToolResult adapts unaudited tool output and wrapped JSON
// arguments into read or job_list evidence. The state consumes advice before
// the result's append hook runs, preserving the model-facing tool-result tail.
func (t *Turn) efficiencyNoteForToolResult(callID, toolName, argsJSON, rawResult string, audit *message.ToolArgsAudit, failed bool) string {
	if t == nil {
		return ""
	}
	name := toolname.Normalize(toolName)
	if name == toolname.JobList {
		// Only a successful default-view snapshot with no active jobs continues
		// the empty-query run; include_finished:true and unknown output reset it.
		result := jobListResultWithoutIgnoredArgsNotes(rawResult, audit)
		empty := !failed && tools.JobListShowsNoActiveJobs(json.RawMessage(argsJSON), result)
		return t.Efficiency.NoteJobListResult(callID, empty)
	}
	var read toolefficiency.ReadObservation
	if !failed && name == toolname.Read {
		header, _, _ := strings.Cut(rawResult, "\n")
		if r := requesttrim.ParseReadResultHeaderRange(header); r.OK {
			read = toolefficiency.ReadObservation{
				Start: r.Start, End: r.End, Total: r.Total,
				Truncated: strings.Contains(header, "truncated="),
			}
			if read.ShouldTrack() {
				read.Path = toolPathFromArgs(json.RawMessage(argsJSON))
			}
		}
	}
	return t.Efficiency.NoteResult(callID, failed, read)
}

// jobListResultWithoutIgnoredArgsNotes removes only the exact ignored-argument
// diagnostic suffix the execution pipeline appended, so parameter diagnostics
// remain visible without breaking the empty-snapshot sentinel match.
func jobListResultWithoutIgnoredArgsNotes(rawResult string, audit *message.ToolArgsAudit) string {
	if audit == nil || len(audit.IgnoredArgs) == 0 {
		return rawResult
	}
	notes := ignoredArgsNotes(audit.IgnoredArgs)
	if len(notes) == 0 {
		return rawResult
	}
	suffix := "\n" + strings.Join(notes, "\n")
	if !strings.HasSuffix(rawResult, suffix) {
		return rawResult
	}
	return strings.TrimSuffix(rawResult, suffix)
}

// jobListToolNote records the job_list efficiency note that remains a complete
// line of the finalized model-facing result, so a restored tool card can strip
// this model-only note while keeping diagnostics and raw output intact.
func jobListToolNote(toolName, note, contextResult string) string {
	if toolname.Normalize(toolName) != toolname.JobList {
		return ""
	}
	note = strings.TrimSpace(note)
	if note == "" {
		return ""
	}
	for line := range strings.SplitSeq(contextResult, "\n") {
		if strings.TrimSpace(line) == note {
			return note
		}
	}
	return ""
}

// appendToolNote returns a fresh notes slice with note appended, leaving the
// published payload/result notes slice untouched.
func appendToolNote(notes []string, note string) []string {
	if note == "" {
		return append([]string(nil), notes...)
	}
	out := make([]string, 0, len(notes)+1)
	out = append(out, notes...)
	return append(out, note)
}
