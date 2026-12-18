// Package convformat defines the plain-text format shared by session export and
// TUI card copy: block labels (User:, Assistant:, etc.) and separator. One format
// for both human and model consumption, token-efficient (no emoji/Markdown).
//
// Merged USER + local !shell cards use LabelLocalShell when copied from the
// TUI. Model context and persisted restore records keep the user role because
// the command output is context supplied by the user-side terminal.
package convformat

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
)

// BlockSep is the separator between blocks. Used by both /export and yy/y3y copy.
const BlockSep = "\n\n---\n\n"

// Label constants for export and copy. No trailing newline; caller adds "\n\n" before content.
const (
	LabelUser      = "User:"
	LabelAssistant = "Assistant:"
	LabelThinking  = "Thinking:"
	LabelBlock     = "Block:"
	LabelError     = "Error:"
	LabelBoundary  = "Boundary:"

	// LabelRuntimeNotice heads a user-role row that the runtime injected (a
	// SubAgent mailbox message, a background job result, a context notice, a
	// checkpoint) rather than one the user wrote, so a reader of an export or
	// compaction archive never mistakes it for a user request.
	LabelRuntimeNotice = "Runtime notice:"
)

const runtimeNoticeLabelPrefix = "Runtime notice"

// RuntimeNoticeLabel returns the block label for a runtime-injected user-role
// row, naming its message kind when known, e.g. "Runtime notice
// (subagent_mailbox):".
func RuntimeNoticeLabel(kind string) string {
	kind = strings.TrimSpace(kind)
	if kind == "" {
		return LabelRuntimeNotice
	}
	return runtimeNoticeLabelPrefix + " (" + kind + "):"
}

// ParseRuntimeNoticeLabel reports whether line is a label produced by
// RuntimeNoticeLabel and returns the kind it names ("" for the bare label).
func ParseRuntimeNoticeLabel(line string) (kind string, ok bool) {
	if line == LabelRuntimeNotice {
		return "", true
	}
	rest, found := strings.CutPrefix(line, runtimeNoticeLabelPrefix+" (")
	if !found {
		return "", false
	}
	kind, found = strings.CutSuffix(rest, "):")
	if !found || kind == "" || strings.ContainsAny(kind, "()") {
		return "", false
	}
	return kind, true
}

const (
	localShellPayloadPrefix   = "local_shell_payload: "
	localShellPayloadVersion  = 3
	legacyShellPayloadVersion = 2
)

type localShellPayload struct {
	Version  int    `json:"version"`
	UserLine string `json:"user_line"`
	Command  string `json:"command"`
	Output   string `json:"output"`
	Failed   bool   `json:"failed"`
}

// LabelLocalShell is the block label for TUI ! terminal runs (client-side bash -c).
// Not the same as TOOL CALL (shell): no LLM/agent round-trip.
const LabelLocalShell = "TERMINAL (!):"

// LocalShellCopyBody builds the plain body after LabelLocalShell.
// command is the string passed to bash -c; output is combined stdout/stderr
// (and any trailing error text the TUI appends). If failed, a final status line is added.
func LocalShellCopyBody(command, output string, failed bool) string {
	return localShellReadableBody(command, strings.TrimSuffix(output, "\n"), failed)
}

// LocalShellBlockString returns a full copy/export-shaped block for one !shell run.
func LocalShellBlockString(command, output string, failed bool) string {
	return BlockString(LabelLocalShell, LocalShellCopyBody(command, output, failed))
}

func localShellReadableBody(command, output string, failed bool) string {
	if command == "" {
		command = "(empty)"
	}
	var b strings.Builder
	b.WriteString("command:\n")
	b.WriteString(command)
	b.WriteString("\n\noutput:\n")
	b.WriteString(output)
	if failed {
		b.WriteString("\n\nstatus: error")
	}
	return b.String()
}

// UserShellReadableBody is the human-readable body under "User:" for merged
// !shell cards used by copy/export/model context. cmd is the command that
// actually ran and is the model-relevant value, including when the original
// input was only a large-paste placeholder.
func UserShellReadableBody(cmd, output string, failed bool) string {
	return localShellReadableBody(cmd, output, failed)
}

func legacyUserShellReadableBody(userLine, cmd, output string, failed bool) string {
	userLine = strings.TrimSpace(userLine)
	if userLine == "" {
		userLine = "!"
	}
	return userLine + "\n\n" + localShellReadableBody(cmd, output, failed)
}

// UserShellPersistedBody appends a machine-readable payload after the
// human-readable body so session restore can roundtrip multiline content.
func UserShellPersistedBody(userLine, cmd, output string, failed bool) string {
	readable := UserShellReadableBody(cmd, output, failed)
	payloadBytes, _ := jsonx.Marshal(localShellPayload{
		Version:  localShellPayloadVersion,
		UserLine: userLine,
		Command:  cmd,
		Output:   output,
		Failed:   failed,
	})
	return readable + "\n\n" + localShellPayloadPrefix + string(payloadBytes)
}

// ToolCallMarkdown formats a tool call as Markdown with optional arguments,
// ignored-argument audit, result, and diff sections.
func ToolCallMarkdown(toolName, args string, ignoredArgs []string, result, diff string) string {
	name := strings.TrimSpace(toolName)
	if name == "" {
		name = "unknown"
	}
	parts := []string{"# Tool call: " + name}
	if args = strings.TrimSpace(args); args != "" && args != "{}" {
		parts = append(parts, "## Arguments\n\n```json\n"+args+"\n```")
	}
	if ignored := IgnoredArgsSection(ignoredArgs); ignored != "" {
		parts = append(parts, ignored)
	}
	if result = strings.TrimSpace(result); result != "" {
		parts = append(parts, "## Result\n\n"+result)
	}
	if diff = strings.TrimSpace(diff); diff != "" {
		parts = append(parts, "## Diff\n\n```diff\n"+diff+"\n```")
	}
	return strings.Join(parts, "\n\n")
}

// IgnoredArgsSection formats the arguments a tool call carried but the runtime
// dropped before execution, so a copy or export keeps the values the tool card
// shows struck through in its header. Callers pass one "path=value (reason)"
// line per dropped argument; blank lines are dropped and no lines yield "".
func IgnoredArgsSection(lines []string) string {
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		if line = strings.TrimSpace(line); line != "" {
			cleaned = append(cleaned, line)
		}
	}
	if len(cleaned) == 0 {
		return ""
	}
	return "## Ignored arguments\n\n" + strings.Join(cleaned, "\n")
}

// IgnoredArgLines renders one line per argument an audit records as dropped:
// "path=value (reason)". Unlike a live tool card, an export has no display
// working directory to relativize paths against, so values keep the spelling of
// the model's original JSON.
func IgnoredArgLines(audit *message.ToolArgsAudit) []string {
	if audit == nil || len(audit.IgnoredArgs) == 0 {
		return nil
	}
	lines := make([]string, 0, len(audit.IgnoredArgs))
	for _, item := range audit.IgnoredArgs {
		path := strings.TrimPrefix(strings.TrimSpace(item.Path), "args.")
		if path == "" {
			continue
		}
		line := path
		if value := ignoredArgValueText(item.ValueJSON); value != "" {
			line += "=" + value
		}
		if label := ignoredArgReasonLabel(item.Reason); label != "" {
			line += " (" + label + ")"
		}
		lines = append(lines, line)
	}
	return lines
}

// ignoredArgReasonLabel explains why one argument did not participate in
// execution. Reasons come from the persisted audit, so the wording must stay
// stable for live cards, copies, and exported sessions alike.
func ignoredArgReasonLabel(reason message.IgnoredToolArgReason) string {
	switch reason {
	case message.IgnoredToolArgReasonShadowed:
		return "earlier duplicate value; the last occurrence was used"
	case message.IgnoredToolArgReasonNull:
		return "null value, treated as unset"
	default:
		return "unrecognized parameter"
	}
}

// ignoredArgValueText renders the audit's original JSON value on one line:
// strings drop their JSON quotes, uninformative scalars (null, false, empty
// containers) render as nothing, and everything else keeps its compact JSON.
// The value is never truncated: a copy or export has no card width to respect,
// and the executed Arguments document only the effective value, so the dropped
// value would otherwise be lost.
func ignoredArgValueText(valueJSON string) string {
	value := strings.TrimSpace(valueJSON)
	if value == "" {
		return ""
	}
	encoded := ""
	dec := json.NewDecoder(strings.NewReader(value))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err == nil {
		switch typed := parsed.(type) {
		case nil:
			return ""
		case string:
			encoded = typed
		case json.Number:
			encoded = typed.String()
		case bool:
			if !typed {
				return ""
			}
			encoded = "true"
		default:
			marshaled, err := jsonx.Marshal(typed)
			if err != nil {
				return collapseWhitespace(value)
			}
			encoded = string(marshaled)
			if encoded == "null" || encoded == "{}" || encoded == "[]" {
				return ""
			}
		}
	} else {
		encoded = value
	}
	return collapseWhitespace(encoded)
}

// collapseWhitespace keeps one dropped argument on one line even when the model
// sent a value with embedded newlines or tabs.
func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// ToolResultMarkdown formats a standalone tool result as Markdown.
func ToolResultMarkdown(toolName, result, diff string) string {
	name := strings.TrimSpace(toolName)
	if name == "" {
		name = "unknown"
	}
	parts := []string{"# Tool result: " + name}
	if result = strings.TrimSpace(result); result != "" {
		parts = append(parts, "## Result\n\n"+result)
	}
	if diff = strings.TrimSpace(diff); diff != "" {
		parts = append(parts, "## Diff\n\n```diff\n"+diff+"\n```")
	}
	return strings.Join(parts, "\n\n")
}

// DoneToolCallMarkdown formats the Done tool copy/export representation. When
// result is a rejection, the reason is shown in a separate paragraph without the
// raw "Done rejected:" prefix.
func DoneToolCallMarkdown(report string, ignoredArgs []string, result string) string {
	parts := []string{"# Tool call: Done"}
	if report = strings.TrimSpace(report); report != "" {
		parts = append(parts, "## Report\n\n"+report)
	}
	if ignored := IgnoredArgsSection(ignoredArgs); ignored != "" {
		parts = append(parts, ignored)
	}
	if reason := DoneRejectedReason(result); reason != "" {
		parts = append(parts, "## Rejection reason\n\n"+reason)
	} else if result = strings.TrimSpace(result); result != "" && !strings.EqualFold(result, "Done") && !strings.EqualFold(result, "Done approved") {
		parts = append(parts, "## Result\n\n"+result)
	}
	return strings.Join(parts, "\n\n")
}

// DoneRejectedReason extracts the user/model-facing reason from a Done rejection.
func DoneRejectedReason(result string) string {
	trimmed := strings.TrimSpace(result)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "done rejected automatically:") {
		return strings.TrimSpace(trimmed[len("Done rejected automatically:"):])
	}
	if strings.HasPrefix(lower, "done rejected:") {
		return strings.TrimSpace(trimmed[len("Done rejected:"):])
	}
	return ""
}

// BlockString returns a single block string "label\n\ncontent" for export/copy.
func BlockString(label, content string) string {
	return label + "\n\n" + content
}

// JoinBlocks joins block strings with BlockSep.
func JoinBlocks(parts []string) string {
	return strings.Join(parts, BlockSep)
}

// TryParseUserShellPersistedMessage detects content saved by AppendContextMessage
// after a local !shell run.
// When ok, caller can rebuild the merged USER+bash TUI block.
func TryParseUserShellPersistedMessage(content string) (userLine, cmd, output string, failed bool, ok bool) {
	c := content
	if strings.HasPrefix(c, LabelUser+"\n\n") {
		c = c[len(LabelUser)+2:]
	}
	lines := strings.Split(c, "\n")
	lastIdx := -1
	for idx, line := range slices.Backward(lines) {
		if strings.TrimSpace(line) == "" {
			continue
		}
		lastIdx = idx
		break
	}
	if lastIdx < 0 {
		return "", "", "", false, false
	}
	lastLine := lines[lastIdx]
	if !strings.HasPrefix(lastLine, localShellPayloadPrefix) {
		return tryParseLegacyUserShellMessage(c)
	}
	var payload localShellPayload
	if err := json.Unmarshal([]byte(strings.TrimPrefix(lastLine, localShellPayloadPrefix)), &payload); err != nil {
		return "", "", "", false, false
	}
	if payload.Version != localShellPayloadVersion && payload.Version != legacyShellPayloadVersion {
		return "", "", "", false, false
	}
	if strings.TrimSpace(payload.UserLine) == "" || payload.UserLine[0] != '!' {
		return "", "", "", false, false
	}
	readable := strings.TrimRight(strings.Join(lines[:lastIdx], "\n"), "\n")
	expectedReadable := UserShellReadableBody(payload.Command, payload.Output, payload.Failed)
	if payload.Version == legacyShellPayloadVersion {
		expectedReadable = legacyUserShellReadableBody(payload.UserLine, payload.Command, payload.Output, payload.Failed)
	}
	// Output captured from a terminal usually ends with a newline; the readable
	// body keeps it verbatim while the reconstruction above trims trailing
	// newlines, so compare with the same normalization instead of exactly.
	if readable != strings.TrimRight(expectedReadable, "\n") {
		return "", "", "", false, false
	}
	return payload.UserLine, payload.Command, payload.Output, payload.Failed, true
}

func tryParseLegacyUserShellMessage(content string) (userLine, cmd, output string, failed bool, ok bool) {
	// Records written before the structured payload existed have no provenance
	// marker. Exact user-authored lookalikes are therefore indistinguishable;
	// require the original !line and executed command to agree to keep this
	// compatibility heuristic as narrow as the legacy format permits.
	const commandSep = "\n\ncommand:\n"
	const outputSep = "\n\noutput:\n"

	commandIdx := strings.Index(content, commandSep)
	if commandIdx <= 0 {
		return "", "", "", false, false
	}
	userLine = strings.TrimSpace(content[:commandIdx])
	if strings.Contains(userLine, "\n") || !strings.HasPrefix(userLine, "!") {
		return "", "", "", false, false
	}
	remainder := content[commandIdx+len(commandSep):]
	before, after, ok := strings.Cut(remainder, outputSep)
	if !ok {
		return "", "", "", false, false
	}
	cmd = before
	if strings.TrimSpace(strings.TrimPrefix(userLine, "!")) != strings.TrimSpace(cmd) {
		return "", "", "", false, false
	}
	output = after
	if before, ok0 := strings.CutSuffix(output, "\n\nstatus: error"); ok0 {
		output = before
		failed = true
	}
	return userLine, cmd, output, failed, true
}
