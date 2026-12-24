package tui

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/mattn/go-runewidth"

	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/tui/terminaltext"
)

func (b *Block) renderTaskCall(width int, spinnerFrame string) []string {
	metrics := newToolCardMetrics(width)
	blockStyle := metrics.blockStyle
	toolCardBg := metrics.toolCardBg
	cardWidth := metrics.cardWidth
	contentWidth := metrics.contentWidth

	args := parseTaskToolArgs(b.Content)
	// The runtime appends its own notes after the JSON payload (e.g. "Note:
	// ignored unrecognized parameter(s): …"); those are the model's
	// diagnostics, and the card shows the argument facts on the header
	// instead of repainting a note line as body text.
	displayResult := b.stripResultNotes(b.ResultContent)
	hasResultText := strings.TrimSpace(displayResult) != ""
	subType := strings.TrimSpace(args.AgentType)
	isActive := b.toolExecutionIsRunning() && spinnerFrame != ""
	prefix := b.renderToolPrefix(spinnerFrame)

	headerLine := renderToolHeaderLine(prefix, b.ToolName)
	if subType != "" {
		headerLine += " " + currentStyles.DimStyle.Render("("+sanitizeToolDisplayText(subType)+")")
	}
	// The delegation card is always expanded behind a bare tool-name header:
	// the description it would summarize is the body's own first section.
	headerLine = buildToolHeaderLine(headerLine, b.ToolProgress, cardWidth, b.toolExecutionIsQueued() && b.ToolQueuedByExecutionEvent, isActive)

	result := []string{headerLine}
	descLines := taskToolExpandedDescriptionLines(b.Content, contentWidth-4)
	if len(descLines) > 0 {
		result = append(result, toolFieldSection(currentStyles.ToolResultExpandedStyle, "Description"))
		for _, line := range descLines {
			result = append(result, "    "+line)
		}
	}
	handle, rest, handleOK := parseTaskToolHandle(displayResult)
	if handleOK || (hasResultText && !b.toolResultIsError() && !b.toolResultIsCancelled()) {
		result = append(result, toolFieldSection(currentStyles.ToolResultExpandedStyle, "Worker"))
		switch {
		case handleOK:
			appendTaskHandleFieldRows(&result, handle, contentWidth)
			// Anything the runtime appended after the JSON payload that is
			// not one of its own notes (a failed call's "Error: …" tail, for
			// instance) renders as a trailing dimmed line under the section,
			// not concatenated back into the structured fields.
			if rest != "" {
				for _, line := range terminaltext.Wrap(sanitizeToolDisplayText(rest), contentWidth) {
					result = append(result, toolFieldBody(currentStyles.DimStyle, line))
				}
			}
		default:
			for _, line := range terminaltext.Wrap(sanitizeToolDisplayText(strings.TrimSpace(displayResult)), contentWidth) {
				result = append(result, toolFieldBody(currentStyles.DimStyle, line))
			}
		}
	} else {
		appendToolOutcome(&result, b, contentWidth, true)
	}
	if strings.TrimSpace(b.DoneSummary) != "" {
		result = append(result, toolFieldSection(currentStyles.ToolResultExpandedStyle, "Completed"))
		for _, line := range toolExpandedTextLines(sanitizeToolDisplayText(b.DoneSummary), contentWidth) {
			result = append(result, "    "+line)
		}
	}
	result = appendToolElapsedToHeader(result, b, cardWidth)
	return b.renderToolCardWithIgnoredArgs(blockStyle, cardWidth, toolCardTitle("TOOL CALL", b.displayLabelID()), result, toolCardBg, cardRailPrefix("tool", b.Focused))
}

// renderTodoCall renders a TodoWrite tool call as a todo list with status markers.
func (b *Block) renderTodoCall(width int, spinnerFrame string) []string {
	metrics := newToolCardMetrics(width)
	blockStyle := metrics.blockStyle
	toolCardBg := metrics.toolCardBg
	cardWidth := metrics.cardWidth
	contentWidth := max(cardWidth-6, 10)

	// Schema-invalid args must still surface what the caller actually passed,
	// so decode the list item by item and keep every well-formed entry.
	todos := decodeTodoCallItems(b.Content)

	prefix := b.renderToolPrefix(spinnerFrame)
	headerLine := renderToolHeaderLine(prefix, b.ToolName)
	headerLine = appendToolHeaderSummary(headerLine, "", mergeHeaderOptions("", b.diagnosticHeaderOptions()), "", cardWidth-4)
	headerLine = buildToolHeaderLine(headerLine, b.ToolProgress, cardWidth, b.toolExecutionIsQueued() && b.ToolQueuedByExecutionEvent, b.toolExecutionIsRunning())

	var result []string
	result = append(result, headerLine)

	// Even when schema validation failed, keep every well-formed entry visible
	// so the card shows what the caller actually passed.
	if len(todos) > 0 && !b.toolResultIsCancelled() {
		if len(todos) > 1 {
			result = append(result, currentStyles.QuestionSeparatorStyle.Render(fmt.Sprintf("  ▸ %d tasks", len(todos))))
		}
		for _, item := range todos {
			appendTodoCallItemLines(&result, item, contentWidth)
		}
	}

	if b.toolResultIsError() && b.ResultContent != "" {
		result = appendErrorResultLines(result, b.stripResultNotes(b.ResultContent), contentWidth)
	} else if b.toolResultIsCancelled() && b.ResultContent != "" {
		result = appendCancelledResultLines(result, b.stripResultNotes(b.ResultContent), contentWidth)
	}
	// Empty list: don't show "(no items)" prominently; just omit the list body

	result = appendToolElapsedToHeader(result, b, cardWidth)
	return b.renderToolCardWithIgnoredArgs(blockStyle, cardWidth, toolCardTitle("TOOL CALL", b.displayLabelID()), result, toolCardBg, cardRailPrefix("tool", b.Focused))
}

// decodeTodoCallItems decodes the todos array item by item so one malformed
// entry cannot hide the remaining well-formed entries on the card.
func decodeTodoCallItems(argsJSON string) []todoCallArgItem {
	var envelope struct {
		Todos []json.RawMessage `json:"todos"`
	}
	if json.Unmarshal([]byte(argsJSON), &envelope) != nil {
		return nil
	}
	items := make([]todoCallArgItem, 0, len(envelope.Todos))
	for _, raw := range envelope.Todos {
		var item todoCallArgItem
		if json.Unmarshal(raw, &item) != nil {
			continue
		}
		items = append(items, item)
	}
	return items
}

// decodeQuestionItemsForDisplay mirrors tools.DecodeQuestionItems but salvages
// every well-formed entry of a partially malformed questions array. The shared
// decoder doubles as the Question tool's execution parser and must stay strict,
// so display gets its own tolerant variant instead.
func decodeQuestionItemsForDisplay(argsJSON string) []tools.QuestionItem {
	var envelope struct {
		Questions []json.RawMessage `json:"questions"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &envelope); err != nil {
		var single struct {
			Questions tools.QuestionItem `json:"questions"`
		}
		if err2 := json.Unmarshal([]byte(argsJSON), &single); err2 == nil && (single.Questions.Question != "" || single.Questions.Header != "") {
			return []tools.QuestionItem{single.Questions}
		}
		return nil
	}
	items := make([]tools.QuestionItem, 0, len(envelope.Questions))
	for _, raw := range envelope.Questions {
		var item tools.QuestionItem
		if json.Unmarshal(raw, &item) != nil {
			continue
		}
		if strings.TrimSpace(item.Question) == "" && strings.TrimSpace(item.Header) == "" {
			continue
		}
		items = append(items, item)
	}
	return items
}

// questionCallKind names which step of the question lifecycle a call performs.
// Ask, asynchronous ask and wait_for share the same tool name and, without
// this row, the same card. The kind is derived only from the durable call
// arguments: a restored transcript keeps the args but has no runtime question
// state, so a label inferred from state would drift (or disappear) after a
// resume. Unparsable or argument-less calls get no label rather than a guess.
// The second return reports whether the call is a wait, decided from the same
// normalized arguments so the body renderer never keys off the label's wording.
func questionCallKind(argsJSON string, questions []tools.QuestionItem) (kind string, waiting bool) {
	args, err := tools.DecodeQuestionArgs(json.RawMessage(argsJSON))
	if err != nil {
		// Keep partial arguments visible on calls rejected by validation.
		var envelope struct {
			Wait    *bool    `json:"wait"`
			WaitFor []string `json:"wait_for"`
		}
		if json.Unmarshal([]byte(argsJSON), &envelope) != nil {
			return "", false
		}
		args = tools.QuestionArgs{Questions: questions, Wait: envelope.Wait, WaitFor: envelope.WaitFor}
	}
	if n := len(args.WaitFor); n > 0 {
		noun := "questions"
		if n == 1 {
			noun = "question"
		}
		return fmt.Sprintf("wait_for (%d %s)", n, noun), true
	}
	if len(args.Questions) == 0 {
		return "", false
	}
	if args.Wait != nil && !*args.Wait {
		return "ask (async)", false
	}
	return "ask", false
}

// renderQuestionCall renders a Question tool call showing the question text and options.
func (b *Block) renderQuestionCall(width int, spinnerFrame string) []string {
	metrics := newToolCardMetrics(width)
	blockStyle := metrics.blockStyle
	toolCardBg := metrics.toolCardBg
	cardWidth := metrics.cardWidth
	contentWidth := max(cardWidth-6, 10)

	questions := decodeQuestionItemsForDisplay(b.Content)

	var answers []tools.QuestionAnswer
	var questionResult tools.QuestionResult
	hasStructuredResult := false
	hasStructuredAnswers := false
	resultNotes := b.ResultNotes
	if !b.toolResultIsError() && !b.toolResultIsCancelled() {
		// Structured results and diagnostics have separate durable fields.
		if parsed, ok := decodeQuestionResult(b.ResultPayload); ok {
			questionResult = parsed
			hasStructuredResult = true
			answers = parsed.Answers
			hasStructuredAnswers = len(questions) > 0 && len(answers) > 0
		}
	}

	prefix := b.renderToolPrefix(spinnerFrame)
	// The card always renders every question in full, so the header does not
	// repeat the first question's text. It still names the call's role, derived
	// purely from the durable arguments, so an async ask, a wait_for and a
	// synchronous ask read as distinct cards at a glance. The role is withheld
	// on errored or cancelled calls: there the failure is the story and the
	// header must stay bare, since a suffix would read as a diagnostic.
	kind, waiting := questionCallKind(b.Content, questions)
	headerLine := renderToolHeaderLine(prefix, b.ToolName)
	headerLine = buildToolHeaderLine(headerLine, b.ToolProgress, cardWidth, b.toolExecutionIsQueued() && b.ToolQueuedByExecutionEvent, b.toolExecutionIsRunning())
	// The role rides the header's tail alongside any live status badge; show it
	// only on settled cards so it never competes with (or truncates away) the
	// queued/running marker, and never reads as a diagnostic on a failed call.
	if kind != "" && !b.toolResultIsError() && !b.toolResultIsCancelled() && !b.toolExecutionIsRunning() && !b.ToolQueuedByExecutionEvent {
		headerLine = appendToolHeaderSuffix(headerLine, currentStyles.DimStyle.Render(" · "+kind), cardWidth-4)
	}

	var result []string
	result = append(result, headerLine)
	// A wait_for call has no questions to render and would otherwise leave an
	// empty body on an always-expanded card; one line of context explains what
	// the blocked call is waiting on without echoing the protocol id.
	if waiting && !b.ResultDone {
		result = append(result, toolFieldInline(currentStyles.QuestionSeparatorStyle, "Waiting for", "an answer asked earlier in this session"))
	}

	for i, q := range questions {
		answer, hasAnswer := questionAnswerForRender(answers, i, q.Header)
		var customAnswers []string
		if len(answer.SelectedIDs) == 0 {
			customAnswers = answer.Selected
		}
		if q.Header != "" {
			// "↳ Label:" like every other card section: ▸ now means "this card
			// toggles", so it cannot double as a section separator.
			result = append(result, toolFieldSection(currentStyles.QuestionSeparatorStyle, sanitizeToolDisplayText(q.Header)))
		}
		if q.Question != "" {
			qText := sanitizeToolDisplayText(strings.ReplaceAll(q.Question, "<br>", "\n"))
			for line := range strings.SplitSeq(qText, "\n") {
				for _, wl := range terminaltext.Wrap("    "+line, contentWidth) {
					result = append(result, currentStyles.ParamValStyle.Render(wl))
				}
			}
		}
		if len(q.Options) > 0 {
			mode := "Single-select"
			if q.Multiple {
				mode = "Multi-select"
			}
			// The numbered list below is self-evidently the options, so the
			// mode carries the only label this section needs.
			result = append(result, currentStyles.DimStyle.Render("    Mode: "+mode))
			for i, opt := range q.Options {
				displayLabel := sanitizeToolDisplayText(opt.Label)
				isSelected := slices.Contains(answer.SelectedIDs, opt.ID)
				marker := " "
				if isSelected {
					marker = "✓"
				}
				optPrefix := fmt.Sprintf("      %s %d. %s", marker, i+1, displayLabel)
				optLine := optPrefix
				if opt.Description != "" {
					descWidth := max(contentWidth-runewidth.StringWidth(optPrefix), 0)
					optLine += " — " + terminaltext.TruncateOneLine(sanitizeToolDisplayText(opt.Description), descWidth)
				}
				// A bare check mark is easy to miss in a long list whose
				// descriptions wrap, so the picked option is emphasised and the
				// alternatives dim into the background.
				if isSelected {
					optLine = currentStyles.QuestionSelectedOptionStyle.Render(optLine)
				} else {
					optLine = currentStyles.DimStyle.Render(optLine)
				}
				result = append(result, optLine)
			}
		}
		switch {
		case hasAnswer && len(q.Options) == 0:
			for _, sel := range answer.Selected {
				result = appendQuestionAnswerLines(result, sel, "    Answer: ", "            ", contentWidth)
			}
		case len(customAnswers) == 1:
			result = appendQuestionAnswerLines(result, customAnswers[0], "    Custom: ", "            ", contentWidth)
		case len(customAnswers) > 1:
			result = append(result, currentStyles.DimStyle.Render("    Custom:"))
			for _, sel := range customAnswers {
				result = appendQuestionAnswerLines(result, sel, "      • ", "        ", contentWidth)
			}
		case len(q.Options) > 0 && !hasStructuredAnswers:
			result = append(result, currentStyles.DimStyle.Render("    Custom: Enabled"))
		}
		if hasAnswer {
			// A non-answered question checks no option, so without this line a
			// cancelled or expired question looks identical to an unanswered one.
			if label := questionOutcomeDisplay(answer.Outcome); label != "" {
				result = append(result, currentStyles.DimStyle.Render("    Outcome: "+label))
			}
			if answer.Reason != "" {
				result = append(result, currentStyles.DimStyle.Render("    Reason: "+sanitizeToolDisplayText(answer.Reason)))
			}
		}
	}

	switch {
	case b.toolResultIsError() && b.ResultContent != "":
		result = appendErrorResultLines(result, b.ResultContent, contentWidth)
	case b.toolResultIsCancelled() && b.ResultContent != "":
		result = appendCancelledResultLines(result, b.ResultContent, contentWidth)
	case hasStructuredResult:
		lines := questionResultDisplayLines(questionResult, hasStructuredAnswers)
		lines = append(lines, resultNotes...)
		if len(lines) > 0 {
			result = append(result, toolFieldMarker(currentStyles.ToolResultStyle, "✓"))
			for _, line := range lines {
				result = appendQuestionAnswerLines(result, line, "    ", "    ", contentWidth)
			}
		}
	case strings.TrimSpace(b.ResultContent) != "":
		result = append(result, toolFieldMarker(currentStyles.ToolResultStyle, "✓"))
		for _, line := range terminaltext.Wrap(sanitizeToolDisplayText(b.ResultContent), contentWidth) {
			result = append(result, currentStyles.ToolResultStyle.Render("    "+line))
		}
	}
	result = appendToolElapsedToHeader(result, b, cardWidth)
	return b.renderToolCardWithIgnoredArgs(blockStyle, cardWidth, toolCardTitle("TOOL CALL", b.displayLabelID()), result, toolCardBg, cardRailPrefix("tool", b.Focused))
}

func questionAnswerForRender(answers []tools.QuestionAnswer, index int, header string) (tools.QuestionAnswer, bool) {
	if index >= 0 && index < len(answers) {
		return answers[index], true
	}
	if strings.TrimSpace(header) == "" {
		return tools.QuestionAnswer{}, false
	}
	for _, answer := range answers {
		if answer.Header == header {
			return answer, true
		}
	}
	return tools.QuestionAnswer{}, false
}

// questionOutcomeDisplay names non-answered outcomes for the card.
func questionOutcomeDisplay(outcome string) string {
	switch outcome {
	case tools.QuestionOutcomeDefaulted:
		return "default adopted by system (not user consent)"
	case tools.QuestionOutcomeNoResponse:
		return "closed without an answer (not user consent)"
	case tools.QuestionOutcomeCancelled:
		return "cancelled"
	case tools.QuestionOutcomeSuperseded:
		return "superseded"
	case tools.QuestionOutcomeError:
		return "error"
	case "", tools.QuestionOutcomeAnswered:
		return ""
	default:
		return "unknown outcome"
	}
}

// renderCancelCall renders a Cancel tool call with semantic display.
// Collapsed view shows the target in its readable short form, the reason (if
// any) and the result status; expanded view renders structured detail rows
// that avoid raw JSON but echo the handle's machine-readable values in full.
func (b *Block) renderCancelCall(width int, spinnerFrame string) []string {
	metrics := newToolCardMetrics(width)
	blockStyle := metrics.blockStyle
	toolCardBg := metrics.toolCardBg
	cardWidth := metrics.cardWidth
	contentWidth := metrics.contentWidth

	args := parseCancelToolArgs(b.Content)
	prefix := b.renderToolPrefix(spinnerFrame)

	// Two-layer task-handle contract shared by the task cards. Context titles
	// and collapsed summaries name a task in its readable short form
	// (extractReadableTarget semantics: "adhoc-7" renders as "#7"; a bare
	// plan-task reference stays a bare number) so a compact line never
	// exposes the internal handle. Expanded field rows echo the
	// machine-readable values in full, task_id included. The header is this
	// card's context title — the cancelled task in that short form plus the
	// reason's first sentence, the same shape delete uses for its own reason.
	target := extractReadableTarget(args.TargetTaskID)
	if target == "" {
		target = "unknown"
	}

	var handle tools.TaskHandle
	handleOK := false
	if b.ResultContent != "" {
		handle, _, handleOK = parseTaskToolHandle(b.ResultContent)
	}
	// The folded card has no Result section, so its state summary belongs on
	// the header. An expanded card keeps it there too, unless the Result
	// section below echoes the handle's own status field — printing both would
	// show the same state twice.
	headerSummary := ""
	if b.Collapsed || !handleOK || handle.Status == "" {
		headerSummary = formatToolResultSummaryLine(b)
	}

	var result []string
	headerLine := renderToolHeaderLine(prefix, b.ToolName) + " " + target
	// The status outranks the reason: it is the result fact the card exists to
	// report, while the reason is an argument echo that yields to it.
	if headerSummary != "" {
		headerLine = appendToolHeaderSummary(headerLine, "", "· "+headerSummary, "", cardWidth-4)
	}
	if reason := toolHeaderProseSummary(args.Reason); reason != "" {
		headerLine = appendToolHeaderSummary(headerLine, "", "("+reason+")", "", cardWidth-4)
	}
	headerLine = buildToolHeaderLine(headerLine, b.ToolProgress, cardWidth, b.toolExecutionIsQueued() && b.ToolQueuedByExecutionEvent, b.toolExecutionIsRunning())
	result = append(result, headerLine)

	if b.Collapsed {
		appendToolOutcome(&result, b, contentWidth, false)
	} else {
		if args.Reason != "" {
			result = append(result, toolFieldSection(currentStyles.ToolResultExpandedStyle, "Reason"))
			for _, line := range terminaltext.Wrap(sanitizeToolDisplayText(args.Reason), contentWidth) {
				result = append(result, currentStyles.DimStyle.Render("    "+line))
			}
		}
		if handleOK {
			// Expanded field layer: echo the machine-readable handle values in
			// full. The task_id row keeps its internal "adhoc-" prefix — the
			// readable "#N" form is reserved for the context-title layer (see
			// the header comment above).
			result = append(result, toolFieldSection(currentStyles.ToolResultExpandedStyle, "Result"))
			appendTaskHandleFieldRow(&result, "status", handle.Status, contentWidth)
			appendTaskHandleFieldRow(&result, "task_id", handle.TaskID, contentWidth)
			appendTaskHandleFieldRow(&result, "agent_id", handle.AgentID, contentWidth)
			appendTaskHandleFieldRow(&result, "message", handle.Message, contentWidth)
		} else if !b.toolResultIsError() && !b.toolResultIsCancelled() {
			result = append(result, toolFieldSection(currentStyles.ToolResultExpandedStyle, "Result"))
			for _, line := range terminaltext.Wrap(sanitizeToolDisplayText(strings.TrimSpace(b.stripResultNotes(b.ResultContent))), contentWidth) {
				result = append(result, currentStyles.DimStyle.Render("    "+line))
			}
		}
		appendToolOutcome(&result, b, contentWidth, true)
		if strings.TrimSpace(b.DoneSummary) != "" {
			result = append(result, toolFieldSection(currentStyles.ToolResultExpandedStyle, "Completed"))
			for _, line := range terminaltext.Wrap(sanitizeToolDisplayText(b.DoneSummary), contentWidth) {
				result = append(result, currentStyles.DimStyle.Render("    "+line))
			}
		}
	}
	result = appendToolElapsedToHeader(result, b, cardWidth)
	return b.renderToolCardWithIgnoredArgs(blockStyle, cardWidth, toolCardTitle("TOOL CALL", b.displayLabelID()), result, toolCardBg, cardRailPrefix("tool", b.Focused))
}

// renderNotifyCall renders a Notify tool call with semantic display.
// Collapsed view shows: target (readable), kind (if any), message summary, result status.
// Expanded view shows more structured details but avoids raw JSON.
func (b *Block) renderNotifyCall(width int, spinnerFrame string) []string {
	metrics := newToolCardMetrics(width)
	blockStyle := metrics.blockStyle
	toolCardBg := metrics.toolCardBg
	cardWidth := metrics.cardWidth
	contentWidth := metrics.contentWidth

	args := parseNotifyToolArgs(b.Content)
	prefix := b.renderToolPrefix(spinnerFrame)
	isActive := b.toolExecutionIsRunning() && spinnerFrame != ""

	target := extractReadableTarget(args.TargetTaskID)

	var result []string
	// The notification card is always expanded behind a bare tool-name
	// header: the message it would summarize is the body's ↳ Message:
	// section, and a target/kind prefix would be the one fact the body
	// never repeats.
	headerLine := renderToolHeaderLine(prefix, b.ToolName)
	headerLine = buildToolHeaderLine(headerLine, b.ToolProgress, cardWidth, b.toolExecutionIsQueued() && b.ToolQueuedByExecutionEvent, isActive)
	result = append(result, headerLine)

	// Target names the referenced task in its readable short form
	// (extractReadableTarget) — the context-title layer of the two-layer
	// contract, the same role a Cancel header plays. Raw handle fields
	// rendered below carry their full machine-readable values.
	if target != "" {
		result = append(result, toolFieldInline(currentStyles.ToolResultExpandedStyle, "Target", sanitizeToolDisplayText(target)))
	}
	if args.Kind != "" {
		result = append(result, toolFieldInline(currentStyles.ToolResultExpandedStyle, "Kind", sanitizeToolDisplayText(args.Kind)))
	}
	if args.Message != "" {
		result = append(result, toolFieldSection(currentStyles.ToolResultExpandedStyle, "Message"))
		for _, line := range terminaltext.Wrap(sanitizeToolDisplayText(args.Message), contentWidth) {
			result = append(result, toolFieldBody(currentStyles.DimStyle, line))
		}
	}
	handle, _, handleOK := parseTaskToolHandle(b.ResultContent)
	// The Result section below prints the handle's own status field, so a
	// top-level "↳ Status:" row would show the same state twice.
	if !handleOK || handle.Status == "" {
		if summary := formatToolResultSummaryLine(b); summary != "" {
			result = append(result, toolSummaryLine(summary))
		}
	}
	if b.ResultContent != "" {
		if handleOK {
			result = append(result, toolFieldSection(currentStyles.ToolResultExpandedStyle, "Result"))
			appendTaskHandleFieldRow(&result, "status", handle.Status, contentWidth)
			// The Target row above already names the task in its readable
			// short form, so echoing the handle's own task_id under Result
			// would only repeat it. The rows that do render carry full
			// machine-readable values, matching the other expanded handle
			// fields.
			appendTaskHandleFieldRow(&result, "agent_id", handle.AgentID, contentWidth)
			appendTaskHandleFieldRow(&result, "message", handle.Message, contentWidth)
		} else if !b.toolResultIsError() && !b.toolResultIsCancelled() {
			result = append(result, toolFieldSection(currentStyles.ToolResultExpandedStyle, "Result"))
			for _, line := range terminaltext.Wrap(sanitizeToolDisplayText(strings.TrimSpace(b.stripResultNotes(b.ResultContent))), contentWidth) {
				result = append(result, toolFieldBody(currentStyles.DimStyle, line))
			}
		}
	}
	appendToolOutcome(&result, b, contentWidth, true)
	if strings.TrimSpace(b.DoneSummary) != "" {
		result = append(result, toolFieldSection(currentStyles.ToolResultExpandedStyle, "Completed"))
		for _, line := range terminaltext.Wrap(sanitizeToolDisplayText(b.DoneSummary), contentWidth) {
			result = append(result, toolFieldBody(currentStyles.DimStyle, line))
		}
	}
	result = appendToolElapsedToHeader(result, b, cardWidth)
	return b.renderToolCardWithIgnoredArgs(blockStyle, cardWidth, toolCardTitle("TOOL CALL", b.displayLabelID()), result, toolCardBg, cardRailPrefix("tool", b.Focused))
}

// appendTaskHandleFieldRow appends one machine-readable task-handle field as a
// nested "↳ Label: value" row, skipping empty values. A value too long for the
// available width wraps onto continuation lines aligned under the value's
// first column, so the width-limited card wrapper never cuts the tail of long
// handle fields such as duplicate suggestions. Every handle echo on the task
// cards (cancel/notify Result sections and the delegate Worker section) goes
// through this row shape so the expanded field layer renders identically.
func appendTaskHandleFieldRow(out *[]string, label, value string, width int) {
	if value == "" {
		return
	}
	labelText := toolArgSectionLabel(label)
	value = sanitizeToolDisplayText(value)
	prefixWidth := terminaltext.Width(toolFieldBodyIndent + toolFieldConnector + labelText + ": ")
	if prefixWidth+terminaltext.Width(value) <= width {
		*out = append(*out, toolFieldNestedInline(currentStyles.DimStyle, labelText, value))
		return
	}
	prefix := toolFieldBodyIndent + currentStyles.ToolFieldConnectorStyle.Render(toolFieldConnector) + toolFieldLabel(currentStyles.DimStyle, labelText) + " "
	// Hang the wrapped value under its own first column. The available width
	// keeps every row inside the card content column; 12 columns is the
	// narrowest fragment worth producing on a very narrow card.
	available := max(width-prefixWidth, 12)
	wrapped := terminaltext.Wrap(value, available)
	*out = append(*out, prefix+currentStyles.DimStyle.Render(wrapped[0]))
	continuation := strings.Repeat(" ", prefixWidth+1)
	for _, line := range wrapped[1:] {
		*out = append(*out, continuation+currentStyles.DimStyle.Render(line))
	}
}

// appendTaskHandleFieldRows renders a parsed delegate/task handle as a
// column of nested field rows under a "Worker" section header. Every
// non-empty field gets its own row, ordered for scannability: identity
// (status/agent_id/task_id), resumption hints (previous_agent_id/
// rehydrated), plan metadata, the runtime message, and finally any
// duplicate warnings with their suggested fix.
func appendTaskHandleFieldRows(out *[]string, h tools.TaskHandle, width int) {
	appendTaskHandleFieldRow(out, "status", h.Status, width)
	appendTaskHandleFieldRow(out, "agent_id", h.AgentID, width)
	// Expanded field layer: the machine-readable task_id renders in full,
	// adhoc- prefix included. The readable "#N" short form belongs to
	// context titles and compact summaries, not to handle echo rows.
	appendTaskHandleFieldRow(out, "task_id", h.TaskID, width)
	appendTaskHandleFieldRow(out, "previous_agent_id", h.PreviousAgentID, width)
	if h.Rehydrated {
		appendTaskHandleFieldRow(out, "rehydrated", "true", width)
	}
	appendTaskHandleFieldRow(out, "plan_task_ref", h.PlanTaskRef, width)
	appendTaskHandleFieldRow(out, "semantic_task_key", h.SemanticTaskKey, width)
	appendTaskHandleFieldRow(out, "message", h.Message, width)
	if h.DuplicateDetected {
		appendTaskHandleFieldRow(out, "duplicate_detected", "true", width)
	}
	appendTaskHandleFieldRow(out, "suggested_task_id", h.SuggestedTaskID, width)
	appendTaskHandleFieldRow(out, "suggested_agent_id", h.SuggestedAgentID, width)
	appendTaskHandleFieldRow(out, "suggested_action", h.SuggestedAction, width)
}
