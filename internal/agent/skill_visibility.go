package agent

import (
	"slices"
	"strings"

	"github.com/keakon/chord/internal/agent/requesttrim"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

// skillReductionGates describes the requesttrim gates that can replace a
// complete skill body with a summary. A zero value means the agent has no
// request-level reduction (SubAgent histories) or reduction is disabled, so
// every successful body inside the turn window stays complete.
//
// MinToolResultsPrune is absent because the skill-history projection drops
// unrelated tool results, so a fallback scan cannot count them. The fallback
// therefore assumes the count gate is satisfied: it reports a body complete
// only when the age or byte gate alone rules the summary out, which never
// paints a body green after reduction could have removed it.
type skillReductionGates struct {
	staleAgeTurns    int
	staleOutputBytes int
}

func skillReductionGatesFromPolicy(policy requesttrim.Policy) skillReductionGates {
	if policy.Disabled {
		return skillReductionGates{}
	}
	return skillReductionGates{
		staleAgeTurns:    policy.StaleAgeTurns,
		staleOutputBytes: policy.StaleOutputBytes,
	}
}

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
// given body digest survives into the current request surface — the window a
// reload would duplicate. The scan stops at the latest user-authored message or
// compaction checkpoint: a body from an earlier turn belongs to work the user
// has already moved past, and a checkpoint replaced the head that held it.
//
// Within the window only the latest successful load of each skill decides the
// state. A newer load supersedes an older body even when the older copy is
// still complete, so the answer always describes the instructions the model is
// actually following.
func skillBodyVisibleInMessages(messages []message.Message, digest string, currentBatch uint64, gates skillReductionGates, surface skillPreparedSurface) bool {
	if strings.TrimSpace(digest) == "" {
		return false
	}
	for _, body := range visibleSkillBodiesInMessages(messages, currentBatch, gates, surface) {
		if body.digest == digest {
			return true
		}
	}
	return false
}

// skillBodyNamesVisibleInMessages returns the skills whose latest complete
// encoded bodies survive the same turn, checkpoint, request-surface, and
// fallback gates as skillBodyVisibleInMessages. Callers that classify several
// skills pay for one transcript scan instead of one scan per digest.
func skillBodyNamesVisibleInMessages(messages []message.Message, currentBatch uint64, gates skillReductionGates, surface skillPreparedSurface) map[string]struct{} {
	visible := make(map[string]struct{})
	for _, body := range visibleSkillBodiesInMessages(messages, currentBatch, gates, surface) {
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
	contentLen int
	batch      uint64
}

func visibleSkillBodiesInMessages(messages []message.Message, currentBatch uint64, gates skillReductionGates, surface skillPreparedSurface) []visibleSkillBody {
	candidates := latestSkillBodyCandidates(messages)
	visible := make([]visibleSkillBody, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.complete(currentBatch, gates, surface) {
			visible = append(visible, visibleSkillBody{name: candidate.name, digest: candidate.digest})
		}
	}
	return visible
}

// latestSkillBodyCandidates returns one body per skill name: the latest
// successful load carrying a complete encoded body inside the current turn.
// Failed loads, name-only envelopes, and durable markers never supersede an
// earlier body, and an older body never keeps a newer summarized body green.
func latestSkillBodyCandidates(messages []message.Message) []skillBodyCandidate {
	if len(messages) == 0 {
		return nil
	}
	start := 0
	for i := range slices.Backward(messages) {
		if messages[i].IsCompactionSummary || message.IsUserAuthored(messages[i]) {
			start = i + 1
			break
		}
	}
	type skillCall struct {
		toolName  string
		skillName string
		batch     uint64
	}
	calls := make(map[string]skillCall)
	for i := start; i < len(messages); i++ {
		msg := &messages[i]
		if msg.Role != message.RoleAssistant {
			continue
		}
		for _, tc := range msg.ToolCalls {
			if strings.TrimSpace(tc.ID) == "" {
				continue
			}
			toolName := tools.NormalizeName(tc.Name)
			skillName := ""
			if toolName == tools.NameSkill {
				skillName = strings.TrimSpace(extractToolArgument(tc.Name, tc.Args))
			}
			calls[tc.ID] = skillCall{toolName: toolName, skillName: skillName, batch: msg.RequestBatch}
		}
	}
	var candidates []skillBodyCandidate
	latest := make(map[string]int, len(calls))
	for i := start; i < len(messages); i++ {
		msg := &messages[i]
		if msg.Role != message.RoleTool || strings.TrimSpace(msg.ToolCallID) == "" {
			continue
		}
		call, ok := calls[msg.ToolCallID]
		if !ok || call.toolName != tools.NameSkill || !restoreSkillResultSucceeded(*msg) {
			continue
		}
		resultDigest, ok := tools.SkillResultBodyDigest(msg.Content)
		if !ok {
			continue
		}
		candidate := skillBodyCandidate{
			name:       call.skillName,
			digest:     resultDigest,
			toolCallID: msg.ToolCallID,
			contentLen: len(msg.Content),
			batch:      call.batch,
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
// the surface does not carry was appended after preparation, so it has not
// been reduced yet; the fallback still applies the age and byte gates so a
// missing surface or a skipped preparation never reports a large aged body as
// complete.
func (c skillBodyCandidate) complete(currentBatch uint64, gates skillReductionGates, surface skillPreparedSurface) bool {
	if content, ok := surface.resultContent(c.toolCallID); ok {
		_, complete := tools.SkillResultBodyDigest(content)
		return complete
	}
	if gates.staleAgeTurns <= 0 || currentBatch == 0 {
		return true
	}
	if c.batch == 0 || currentBatch < c.batch {
		// No trustworthy batch for this result: only a body the stale gate
		// cannot shrink is safe to report complete.
		return c.contentLen <= gates.staleOutputBytes
	}
	age := int(currentBatch - c.batch)
	return age < gates.staleAgeTurns || c.contentLen <= gates.staleOutputBytes
}
