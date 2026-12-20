package agent

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/keakon/chord/internal/agent/requesttrim"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

// User decisions are the answers the user gave to questions. An answer is not
// prose the user typed, so message.IsUserAuthored leaves it out of every
// "what did the user say" surface, and a synchronous answer even travels as a
// tool result. Both forms are still the user's own choice — an authorization
// granted through a question must outlive the window that holds it exactly
// like a typed instruction would — so they are collected as their own
// evidence kind and carried in their own session-anchor list.
//
// Only the answered outcome is a decision. A system default, a question
// closed without a response, and a cancelled or superseded question are
// never user consent.

const (
	userDecisionEvidenceTitle  = "User decision"
	userDecisionEvidenceReason = "The user chose this answer to a question. The complete decision, including any option description that limits authorization, is carried in Session Anchors; this shortened evidence excerpt is not a complete authorization."
	// userDecisionAnswersMarker prefilters tool results before the JSON decode:
	// a question tool result always carries an answers array when it reports
	// a decision, and jsonx encodes it without spaces.
	userDecisionAnswersMarker = `"answers":[`
)

// toolCallLookup resolves the assistant tool call a tool result answers.
type toolCallLookup func(callID string) (message.ToolCall, bool)

func buildUserDecisionEvidence(source, text string) evidenceItem {
	item := buildEvidenceItem(evidenceUserDecision, userDecisionEvidenceTitle, userDecisionEvidenceReason, source, requesttrim.TextSnippet(text, compactUserConstraintExcerptChars))
	// Keep the full choice for the durable anchor. The evidence excerpt is only
	// a prompt-sized reminder and may not contain the complete authorization.
	item.Key = string(evidenceUserDecision) + "\x00" + text
	item.AnchorText = text
	return item
}

// userDecisionEntry is one answered question: text is the bounded decision
// line carried as an anchor, and surface is every text the model saw for the
// same answer (the rendered answer message, or the question, the chosen labels
// with their option IDs and descriptions). A constraints quote copied from any
// of it selects this decision.
type userDecisionEntry struct {
	text    string
	surface string
}

// userDecisionTexts returns the user decisions msg records: the decision of a
// recorded question result, or every answered entry of a question tool
// result, paired with the question call it answers through lookup.
func userDecisionTexts(msg message.Message, lookup toolCallLookup) []userDecisionEntry {
	if text, ok := message.AnsweredQuestionDecisionText(msg); ok {
		return []userDecisionEntry{{text: text, surface: text + "\n" + msg.Content}}
	}
	if msg.Role != message.RoleTool {
		return nil
	}
	return questionToolResultDecisions(msg, lookup)
}

// questionToolResultDecisions renders the answered entries of a synchronous
// question tool result. The result carries only each answer's header, so the
// question text comes from the call arguments, matched by tool call ID the
// same way a Done rejection is paired with its Done call: a tool result that
// merely looks like a question result is not the user's answer. An answer
// without selected values (a wait that reports only the outcome of a decision
// delivered earlier) adds nothing and is skipped.
func questionToolResultDecisions(msg message.Message, lookup toolCallLookup) []userDecisionEntry {
	callID := strings.TrimSpace(msg.ToolCallID)
	if callID == "" || lookup == nil {
		return nil
	}
	raw := msg.ToolPayload
	if raw == "" {
		raw = msg.Content
	}
	if !strings.Contains(raw, userDecisionAnswersMarker) {
		return nil
	}
	var result tools.QuestionResult
	if json.Unmarshal([]byte(raw), &result) != nil || len(result.Answers) == 0 {
		return nil
	}
	call, ok := lookup(callID)
	if !ok || tools.NormalizeName(call.Name) != tools.NameQuestion {
		return nil
	}
	// A wait_for call has no question items; its answers still pair by header
	// alone.
	args, _ := tools.DecodeQuestionArgs(call.Args)
	used := make([]bool, len(args.Questions))
	var out []userDecisionEntry
	for _, answer := range result.Answers {
		if answer.Outcome != tools.QuestionOutcomeAnswered || len(answer.Selected) == 0 {
			continue
		}
		header, question := answer.Header, ""
		var item tools.QuestionItem
		for i, candidate := range args.Questions {
			if !used[i] && strings.TrimSpace(candidate.Header) == strings.TrimSpace(answer.Header) {
				used[i] = true
				item = candidate
				header, question = candidate.Header, candidate.Question
				break
			}
		}
		if strings.TrimSpace(header) == "" {
			header = answer.QuestionID
		}
		answers := answer.Selected
		surface := []string{header, question}
		if options := answer.SelectedOptions(item); len(options) > 0 {
			answers = make([]string, len(options))
			for i, option := range options {
				answers[i] = message.QuestionAnswerText(option.Label, option.Description)
				surface = append(surface, fmt.Sprintf("%s (id=%s)", option.Label, option.ID), option.Description)
			}
		} else {
			surface = append(surface, answer.Selected...)
		}
		if text := message.FormatQuestionDecision(header, question, answers); text != "" {
			out = append(out, userDecisionEntry{text: text, surface: text + "\n" + strings.Join(surface, "\n")})
		}
	}
	return out
}

// questionCallLookupFromMessages indexes the question calls of messages on
// first use, so a scan that never meets a question result costs nothing.
func questionCallLookupFromMessages(messages []message.Message) toolCallLookup {
	var calls map[string]message.ToolCall
	return func(callID string) (message.ToolCall, bool) {
		if calls == nil {
			calls = make(map[string]message.ToolCall)
			for _, msg := range messages {
				if msg.Role != message.RoleAssistant {
					continue
				}
				for _, call := range msg.ToolCalls {
					if tools.NormalizeName(call.Name) == tools.NameQuestion {
						calls[call.ID] = call
					}
				}
			}
		}
		call, ok := calls[callID]
		return call, ok
	}
}

// contextToolCall resolves a tool call from the live context. It scans
// newest-first because a tool result is recorded right after its call; the
// arguments are cloned since the scanned message must not escape the lock.
func (a *MainAgent) contextToolCall(callID string) (message.ToolCall, bool) {
	if a == nil || a.ctxMgr == nil || callID == "" {
		return message.ToolCall{}, false
	}
	var found message.ToolCall
	ok := false
	a.ctxMgr.ScanBackward(func(msg *message.Message) bool {
		if msg.Role != message.RoleAssistant {
			return false
		}
		for _, call := range msg.ToolCalls {
			if call.ID == callID {
				found = message.ToolCall{ID: call.ID, Name: call.Name, Args: slices.Clone(call.Args)}
				ok = true
				return true
			}
		}
		return false
	})
	return found, ok
}

// userDecisionSource is one answered question found in a transcript, with its
// position so selections can be ordered by when the user answered.
type userDecisionSource struct {
	text    string
	surface string
	order   int
}

func userDecisionsInMessages(messages []message.Message) []userDecisionSource {
	lookup := questionCallLookupFromMessages(messages)
	var out []userDecisionSource
	for i, msg := range messages {
		if msg.IsCompactionSummary {
			continue
		}
		for _, entry := range userDecisionTexts(msg, lookup) {
			out = append(out, userDecisionSource{text: entry.text, surface: entry.surface, order: i + 1})
		}
	}
	return out
}

// matchUserDecision resolves a model quote against the answered questions of
// the live window. A quote may name any part of what the model saw for a
// decision (its header, the question, the selected label with its option ID,
// or the option description); it must identify one question, and when that
// question was answered more than once the latest answer wins.
func matchUserDecision(decisions []userDecisionSource, quote string) (userDecisionSource, bool, error) {
	var match userDecisionSource
	matchedHeader := ""
	found := false
	for _, decision := range decisions {
		if !strings.Contains(decision.surface, quote) {
			continue
		}
		header := userDecisionHeaderKey(decision.text)
		if found && header != matchedHeader {
			return userDecisionSource{}, false, fmt.Errorf("quote matches multiple answered questions; copy the complete intended answer")
		}
		if !found || decision.order >= match.order {
			match = decision
		}
		matchedHeader = header
		found = true
	}
	return match, found, nil
}

// userDecisionHeaderKey is the identity of a decision line: the question
// header it starts with, normalized like every other anchor key.
func userDecisionHeaderKey(line string) string {
	return anchorDedupKey(message.QuestionDecisionHeader(line))
}

func userDecisionEvidenceInTimeOrder(items []evidenceItem) []evidenceItem {
	ordered := make([]evidenceItem, 0, len(items))
	for _, item := range items {
		if item.Kind == evidenceUserDecision {
			ordered = append(ordered, item)
		}
	}
	slices.SortStableFunc(ordered, func(a, b evidenceItem) int {
		return a.Sequence - b.Sequence
	})
	return ordered
}

// mergeUserDecisionAnchors folds this window's decisions into the carried
// list in answer order. A decision already carried verbatim keeps its place;
// a new answer to a question with the same header replaces the earlier
// answer, so an authorization the user revised never stays listed beside its
// replacement.
func mergeUserDecisionAnchors(previous []string, items []evidenceItem) []string {
	next := slices.Clone(previous)
	for _, item := range userDecisionEvidenceInTimeOrder(items) {
		line := compactionEvidenceAnchorLine(item)
		if line == "" {
			continue
		}
		key := anchorDedupKey(line)
		if slices.ContainsFunc(next, func(existing string) bool { return anchorDedupKey(existing) == key }) {
			continue
		}
		if header := userDecisionHeaderKey(line); header != "" {
			next = slices.DeleteFunc(next, func(existing string) bool {
				return userDecisionHeaderKey(existing) == header
			})
		}
		next = append(next, line)
	}
	return next
}
