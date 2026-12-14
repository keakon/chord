package agent

import (
	"slices"
	"strings"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

// skillPreparedSurface is the latest actual prepared LLM request surface. The
// messages are borrowed read-only agent state: the reduction path replaces the
// stored slice wholesale and never mutates a message in place, so a snapshot
// stays consistent after the lock is released.
type skillPreparedSurface struct {
	messages []message.Message
}

func (s skillPreparedSurface) present() bool { return len(s.messages) > 0 }

// resultContent returns the content the prepared request carried for one tool
// call. Callers use it to decide body completeness against the actual surface
// instead of predicting what requesttrim would do.
func (s skillPreparedSurface) resultContent(toolCallID string) (string, bool) {
	if strings.TrimSpace(toolCallID) == "" {
		return "", false
	}
	for i := range s.messages {
		msg := &s.messages[i]
		if msg.Role == message.RoleTool && msg.ToolCallID == toolCallID {
			return msg.Content, true
		}
	}
	return "", false
}

// skillBodyVisibleInMessages reports whether a complete skill result with the
// given body digest is the instructions the current turn is following — the
// window a reload would duplicate. The scan stops at the latest user-authored
// message or compaction checkpoint: a body from an earlier turn belongs to
// work the user has already moved past, and a checkpoint replaced the head
// that held it.
//
// Within the window only the latest successful load of each skill decides the
// state. A newer load supersedes an older body even when the older copy is
// still complete, so the answer always describes the instructions the model is
// actually following. Request-level reduction keeps that latest body complete,
// so it is visible even when the prepared surface is absent or does not carry
// the call yet; a surface that carries a summarized copy still wins, because
// it is the request the model actually saw. bodyHistoryAvailable is false while
// a session switch still sees the replaced session's unchanged history.
func skillBodyVisibleInMessages(messages []message.Message, digest string, surface skillPreparedSurface, bodyHistoryAvailable bool) bool {
	if !bodyHistoryAvailable || strings.TrimSpace(digest) == "" {
		return false
	}
	for _, body := range visibleSkillBodiesInMessages(messages, surface) {
		if body.digest == digest {
			return true
		}
	}
	return false
}

// skillBodyNamesVisibleInMessages returns the skills whose latest complete
// encoded bodies survive the same turn, checkpoint, and request-surface checks
// as skillBodyVisibleInMessages. Callers that classify several skills pay for
// one transcript scan instead of one scan per digest.
func skillBodyNamesVisibleInMessages(messages []message.Message, surface skillPreparedSurface, bodyHistoryAvailable bool) map[string]struct{} {
	visible := make(map[string]struct{})
	if !bodyHistoryAvailable {
		return visible
	}
	for _, body := range visibleSkillBodiesInMessages(messages, surface) {
		if body.name != "" {
			visible[body.name] = struct{}{}
		}
	}
	return visible
}

type visibleSkillBody struct {
	name   string
	digest string
}

// skillBodyCandidate is the latest successful load of one skill in the window.
type skillBodyCandidate struct {
	name       string
	digest     string
	toolCallID string
}

func visibleSkillBodiesInMessages(messages []message.Message, surface skillPreparedSurface) []visibleSkillBody {
	candidates := latestSkillBodyCandidates(messages)
	visible := make([]visibleSkillBody, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.complete(surface) {
			visible = append(visible, visibleSkillBody{name: candidate.name, digest: candidate.digest})
		}
	}
	return visible
}

// currentTurnSkillBodyCalls returns the tool-call IDs of the bodies requesttrim
// must keep complete: the latest successful load of each skill inside the
// current real user turn. Synthetic user-role messages do not end the turn;
// a checkpoint or a new user message does. Older duplicates and earlier-turn
// bodies are intentionally absent, so they keep their ordinary reduction rules.
func currentTurnSkillBodyCalls(messages []message.Message) map[string]struct{} {
	candidates := latestSkillBodyCandidates(messages)
	if len(candidates) == 0 {
		return nil
	}
	calls := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		calls[candidate.toolCallID] = struct{}{}
	}
	return calls
}

// hasCurrentTurnSkillBody reports whether the final turn in messages holds a
// latest complete body. Callers use it to decide whether a new turn boundary
// must re-run reduction instead of reusing a surface that still protects it.
func hasCurrentTurnSkillBody(messages []message.Message) bool {
	return len(latestSkillBodyCandidates(messages)) > 0
}

// currentTurnStart returns the index after the latest real user message or
// compaction checkpoint. Synthetic user-role messages do not end a turn.
func currentTurnStart(messages []message.Message) int {
	for i := range slices.Backward(messages) {
		if messages[i].IsCompactionSummary || message.IsUserAuthored(messages[i]) {
			return i + 1
		}
	}
	return 0
}

// turnBoundaryAfter reports whether messages[boundary:] contains a real user
// turn or a compaction checkpoint.
func turnBoundaryAfter(messages []message.Message, boundary int) bool {
	if boundary < 0 {
		boundary = 0
	}
	if boundary >= len(messages) {
		return false
	}
	return currentTurnStart(messages[boundary:]) > 0
}

// latestSkillBodyCandidates returns one body per skill name: the latest
// successful load carrying a complete encoded body inside the current turn.
// Failed loads, name-only envelopes, and durable markers never supersede an
// earlier body, and an older body never keeps a newer summarized body green.
func latestSkillBodyCandidates(messages []message.Message) []skillBodyCandidate {
	if len(messages) == 0 {
		return nil
	}
	start := currentTurnStart(messages)
	// Only a skill declaration names a body. A later declaration of the same
	// call ID as another tool supersedes it, so the result stops matching.
	// Call IDs are opaque: register and look them up verbatim, trimming only
	// to detect an empty ID.
	calls := make(map[string]string)
	for i := start; i < len(messages); i++ {
		msg := &messages[i]
		if msg.Role != message.RoleAssistant {
			continue
		}
		for _, tc := range msg.ToolCalls {
			if strings.TrimSpace(tc.ID) == "" {
				continue
			}
			if tools.NormalizeName(tc.Name) != tools.NameSkill {
				delete(calls, tc.ID)
				continue
			}
			calls[tc.ID] = strings.TrimSpace(extractToolArgument(tc.Name, tc.Args))
		}
	}
	var candidates []skillBodyCandidate
	latest := make(map[string]int, len(calls))
	for i := start; i < len(messages); i++ {
		msg := &messages[i]
		if msg.Role != message.RoleTool || strings.TrimSpace(msg.ToolCallID) == "" {
			continue
		}
		name, ok := calls[msg.ToolCallID]
		if !ok || !restoreSkillResultSucceeded(*msg) {
			continue
		}
		resultDigest, ok := tools.SkillResultBodyDigest(msg.Content)
		if !ok {
			continue
		}
		candidate := skillBodyCandidate{
			name:       name,
			digest:     resultDigest,
			toolCallID: msg.ToolCallID,
		}
		if index, seen := latest[candidate.name]; seen {
			candidates[index] = candidate
			continue
		}
		latest[candidate.name] = len(candidates)
		candidates = append(candidates, candidate)
	}
	return candidates
}

// complete reports whether this load's instructions survive request reduction.
// The actual prepared surface wins whenever it carries the call: its content
// either still holds the full encoded body or reduction replaced it. Anything
// the surface does not carry was appended after preparation, and the current
// turn's latest body is exactly what requesttrim protects, so it is complete.
func (c skillBodyCandidate) complete(surface skillPreparedSurface) bool {
	if content, ok := surface.resultContent(c.toolCallID); ok {
		_, complete := tools.SkillResultBodyDigest(content)
		return complete
	}
	return true
}
