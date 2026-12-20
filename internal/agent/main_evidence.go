package agent

import (
	"strings"

	"github.com/keakon/chord/internal/agent/requesttrim"
	"github.com/keakon/chord/internal/message"
)

const checkpointToolErrorReason = "This records a past failure, not its current resolution status; check later outcomes before treating it as a blocker."

func (a *MainAgent) recordEvidenceFromMessage(msg message.Message) {
	a.recordEvidenceFromMessageWithCalls(msg, a.contextToolCall)
}

// recordEvidenceFromMessageWithCalls records msg's evidence; questionCalls
// pairs a question tool result with the call that asked it.
func (a *MainAgent) recordEvidenceFromMessageWithCalls(msg message.Message, questionCalls toolCallLookup) {
	if msg.IsCompactionSummary {
		return
	}
	if item, ok := subAgentMailboxEvidence(msg, "runtime SubAgent mailbox"); ok {
		a.addEvidenceCandidate(item)
		return
	}
	// An answered question is a user decision even though it is neither user
	// prose nor, for a synchronous answer, a user-role message.
	for _, entry := range userDecisionTexts(msg, questionCalls) {
		a.addEvidenceCandidate(buildUserDecisionEvidence("runtime question answer", entry.text))
	}
	if msg.Role == message.RoleUser && !message.IsUserAuthored(msg) {
		return
	}
	if strings.TrimSpace(msg.Content) == "" && len(msg.Parts) == 0 && strings.TrimSpace(msg.ToolDiff) == "" {
		return
	}
	text := message.UserPromptInstructionText(msg)
	switch msg.Role {
	case message.RoleUser:
		switch {
		case looksLikeUserCorrection(text):
			a.addEvidenceCandidate(buildUserCorrectionEvidence("runtime user message", text))
		case looksLikeStatedConstraint(text):
			a.addEvidenceCandidate(buildStatedConstraintEvidence("runtime user message", text))
		case isPlainUserRequestForCompaction(text):
			a.addEvidenceCandidate(buildLatestUserRequestEvidence("runtime user message", text))
		}
	case message.RoleTool:
		if reason, ok := extractDoneRejectedReason(text); ok {
			a.addEvidenceCandidate(buildDoneRejectedEvidence("runtime tool result", reason))
		} else if reason, ok := extractToolRejectedByUserReason(text); ok && isPlainUserRequestForCompaction(reason) {
			a.addEvidenceCandidate(buildToolRejectionEvidence("runtime tool rejection reason", reason))
		}
		if message.IsToolResultErrorMessage(msg) {
			item := buildEvidenceItem(
				evidenceToolError,
				"Latest failing tool result",
				checkpointToolErrorReason,
				"runtime tool result",
				requesttrim.TextSnippet(text, 800),
			)
			a.addToolEvidenceCandidate(item, msg)
		}
		if strings.TrimSpace(msg.ToolDiff) != "" && !notesStateOnlyToolDiff(msg) {
			item := buildEvidenceItem(
				evidenceToolDiff,
				"Recent code diff",
				"The next continuation may depend on the exact recent code change.",
				"runtime tool diff",
				requesttrim.TextSnippet(msg.ToolDiff, 700),
			)
			a.addToolEvidenceCandidate(item, msg)
		}
	}
}

func (a *MainAgent) resetRuntimeEvidenceFromMessages(messages []message.Message) {
	a.clearEvidenceCandidates()
	// The rebuilt list may not be the live context yet, so question results
	// pair with calls from the same list.
	questionCalls := questionCallLookupFromMessages(messages)
	for _, msg := range messages {
		a.recordEvidenceFromMessageWithCalls(msg, questionCalls)
	}
}

// notesStateOnlyToolDiff reports whether a completed file-editing tool result
// wrote only agent-owned note or plan documents (.chord/notes, .chord/plans).
// Those writes are task state, not code: the checkpoint re-loads the documents
// the model registered as state files, so an evidence excerpt would only
// restate content the continuation already receives, while taking the pack's
// single required diff slot — and the notes write tends to be the newest diff
// exactly when compaction fires. A call that also touched checkout content
// keeps its diff, and a result whose write targets were not recorded keeps it
// too: an unclassifiable diff stays evidence instead of being dropped on a
// guess.
func notesStateOnlyToolDiff(msg message.Message) bool {
	state := msg.FileState
	if state == nil {
		return false
	}
	matched := false
	for _, write := range state.Writes {
		if strings.TrimSpace(write.Path) == "" {
			continue
		}
		if !isNotesStatePath(write.Path) {
			return false
		}
		matched = true
	}
	for _, change := range state.Changes {
		for _, path := range []string{change.Path, change.TargetPath} {
			if strings.TrimSpace(path) == "" {
				continue
			}
			if !isNotesStatePath(path) {
				return false
			}
			matched = true
		}
	}
	return matched
}
