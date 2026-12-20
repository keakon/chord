package agent

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

// Session anchors are the immutable part of a compaction checkpoint.
//
// Compaction is recursive: every run feeds the previous checkpoint back to the
// summarizer as ordinary transcript, so whatever the model chooses not to
// restate is gone for good after a few rounds. The original request and the
// standing constraints are exactly the facts that must not decay that way —
// they are stated once, early, and never repeated, so each compaction is a
// fresh chance to drop them. Anchors are therefore copied forward verbatim and
// the summarizer is told not to reproduce them.
const (
	compactAnchorsMaxConstraints          = tools.MaxCompactContextConstraints
	compactAnchorsOriginalConstraintChars = 240
	compactAnchorsRequestChars            = message.CompactionAnchorRequestChars
	// compactAnchorsDecisionMaxBytes bounds the decisions every checkpoint
	// carries verbatim, on the scale of the retained-recent budget (about 4K
	// tokens of English text). Any single-choice or typed answer at the
	// question field limits fits whole; only a multi-choice answer whose
	// option descriptions together exceed the budget can be left out.
	compactAnchorsDecisionMaxBytes = 2 * tools.MaxQuestionTextBytes
	// When the constraint list overflows, the oldest entries are kept as well
	// as the newest: early constraints tend to be project-wide ground rules,
	// while recent ones describe the task at hand. Only the middle is dropped.
	compactAnchorsKeepOldest = 4
)

type compactionAnchors struct {
	OriginalRequest string
	Constraints     []string
	// SupersededConstraints are constraints a later contradictory user instruction
	// superseded (e.g. "不要修改 X" superseded by "修改 X"). They stay in the
	// checkpoint under their own labeled list, so the model sees the history of
	// directions instead of silently losing the old one.
	SupersededConstraints []string
	// OmittedNote reports constraints dropped by the bounded anchor window; the
	// full list remains in the archived session history. Carried forward across
	// compactions so the omission stays visible instead of being silently
	// re-lost.
	OmittedNote string
	// Decisions are the user's answers to questions (see
	// compaction_user_decisions.go), one line per question header. They are
	// kept apart from Constraints: a later answer to the same question
	// replaces the earlier one, while a constraint is only ever superseded by
	// a contradicting instruction.
	Decisions []string
	// DecisionsOmittedNote is OmittedNote for the bounded decision list.
	DecisionsOmittedNote string
}

func (a compactionAnchors) empty() bool {
	return strings.TrimSpace(a.OriginalRequest) == "" && len(a.Constraints) == 0 &&
		len(a.SupersededConstraints) == 0 && len(a.Decisions) == 0 && a.DecisionsOmittedNote == ""
}

type compactionAnchorsSection int

const (
	anchorsSectionRequest compactionAnchorsSection = iota
	anchorsSectionConstraints
	anchorsSectionDecisions
	anchorsSectionSuperseded
)

// latestCompactionAnchors lifts the anchors block out of the most recent
// checkpoint in the history, so a new compaction inherits it instead of hoping
// the summarizer reproduces it.
func latestCompactionAnchors(messages []message.Message) compactionAnchors {
	for _, msg := range slices.Backward(messages) {
		if msg.Role != message.RoleUser || !msg.IsCompactionSummary {
			continue
		}
		return parseCompactionAnchors(message.CompactionAnchorsSection(msg.Content))
	}
	return compactionAnchors{}
}

func parseCompactionAnchors(section string) compactionAnchors {
	section = strings.TrimSpace(section)
	if section == "" {
		return compactionAnchors{}
	}
	var anchors compactionAnchors
	current := anchorsSectionRequest
	for raw := range strings.SplitSeq(section, "\n") {
		line := strings.TrimSpace(raw)
		switch line {
		case "":
			continue
		case message.CompactionAnchorsRequestLabel:
			current = anchorsSectionRequest
			continue
		case message.CompactionAnchorsConstraintsLabel:
			current = anchorsSectionConstraints
			continue
		case message.CompactionAnchorsDecisionsLabel:
			current = anchorsSectionDecisions
			continue
		case message.CompactionAnchorsSupersededLabel:
			current = anchorsSectionSuperseded
			continue
		}
		bullet, ok := strings.CutPrefix(line, "- ")
		if !ok {
			// A bare line inside a bounded list is its overflow note; carry it
			// through parsing so the next compaction can re-emit it.
			if current == anchorsSectionConstraints && anchors.OmittedNote == "" {
				anchors.OmittedNote = strings.TrimSpace(line)
			}
			if current == anchorsSectionDecisions && anchors.DecisionsOmittedNote == "" {
				anchors.DecisionsOmittedNote = strings.TrimSpace(line)
			}
			continue
		}
		bullet = strings.TrimSpace(bullet)
		if bullet == "" {
			continue
		}
		switch current {
		case anchorsSectionConstraints:
			anchors.Constraints = append(anchors.Constraints, bullet)
		case anchorsSectionDecisions:
			anchors.Decisions = append(anchors.Decisions, bullet)
		case anchorsSectionSuperseded:
			anchors.SupersededConstraints = append(anchors.SupersededConstraints, bullet)
		default:
			if anchors.OriginalRequest == "" {
				anchors.OriginalRequest = bullet
			}
		}
	}
	return anchors
}

// isAnchorConstraintKind reports the evidence kinds that carry anchor authority.
// Imperative corrections ("不要改动公开 API") and declarative stated constraints
// ("保持现有 API 行为不变") are both standing instructions that must survive
// recursive compaction, so both are folded into the anchor block rather than
// left for the summarizer to restate.
func isAnchorConstraintKind(kind evidenceKind) bool {
	return kind == evidenceUserCorrection || kind == evidenceStatedConstraint
}

// constraintEvidenceInTimeOrder returns the anchor-bearing evidence sorted
// oldest instruction first. Evidence selection deliberately orders items newest
// first (highest priority and most recent lead the checkpoint), but the
// supersede fold below is a state machine over time: replaying it newest-first
// would let an older instruction supersede the newest one and leave the stale
// direction active, inverting "the latest user request wins".
func constraintEvidenceInTimeOrder(items []evidenceItem) []evidenceItem {
	ordered := make([]evidenceItem, 0, len(items))
	for _, item := range items {
		if isAnchorConstraintKind(item.Kind) {
			ordered = append(ordered, item)
		}
	}
	slices.SortStableFunc(ordered, func(a, b evidenceItem) int {
		return a.Sequence - b.Sequence
	})
	return ordered
}

// buildCompactionAnchors carries the previous anchors forward untouched and
// appends constraints that are new in this compaction window. The original
// request is written once and never rewritten: a later compaction sees a
// history that already starts with a checkpoint, so re-deriving it there would
// replace the real first request with whatever the summary happens to say.
func buildCompactionAnchors(previous compactionAnchors, originalRequest string, evidenceItems []evidenceItem) compactionAnchors {
	next := compactionAnchors{
		OriginalRequest:       previous.OriginalRequest,
		Constraints:           slices.Clone(previous.Constraints),
		SupersededConstraints: slices.Clone(previous.SupersededConstraints),
		Decisions:             mergeUserDecisionAnchors(previous.Decisions, evidenceItems),
	}
	if next.OriginalRequest == "" {
		next.OriginalRequest = message.CompactionAnchorLine(originalRequest, compactAnchorsRequestChars)
	}

	// The original request is carried verbatim as the anchors' Original request
	// line, and the constraint window derives a shorter excerpt of the same
	// message. Keeping both repeats one instruction in two truncated forms, so
	// the derived copy is dropped from the active list while the request line
	// stays available to supersession matching: a later contradictory
	// instruction still retires it into SupersededConstraints instead of
	// co-existing with it. The direction is active until such a contradiction
	// retired it, whether the derived copy came from an earlier checkpoint or
	// from this window's evidence.
	originalSource := checkpointRequestSource(originalRequest)
	originalBasis := strings.TrimSpace(next.OriginalRequest)
	if originalBasis == "" {
		originalBasis = originalRequest
	}
	originalConstraint := message.CompactionAnchorLine(originalBasis, compactAnchorsOriginalConstraintChars)
	originalKey := anchorDedupKey(originalConstraint)
	virtualOriginal := ""
	if originalConstraint != "" && !slices.ContainsFunc(previous.SupersededConstraints, func(line string) bool {
		return anchorDedupKey(line) == originalKey
	}) {
		next.Constraints = slices.DeleteFunc(next.Constraints, func(line string) bool {
			return anchorDedupKey(line) == originalKey
		})
		virtualOriginal = originalConstraint
	}

	seen := make(map[string]struct{}, len(next.Constraints)+len(evidenceItems))
	for _, constraint := range next.Constraints {
		seen[anchorDedupKey(constraint)] = struct{}{}
	}
	if virtualOriginal != "" {
		seen[originalKey] = struct{}{}
	}
	// appendConstraintLine runs the shared append path for one candidate
	// constraint line: dedup against everything already active (including the
	// virtual original-request copy), then the supersede fold. An empty line
	// or a duplicate is dropped without appending.
	appendConstraintLine := func(line string) {
		if line == "" {
			return
		}
		key := anchorDedupKey(line)
		if _, ok := seen[key]; ok {
			return
		}
		// A contradictory new instruction supersedes the matching old constraint
		// instead of co-existing with it (e.g. "修改 X" supersedes "不要修改 X"). The
		// superseded line stays in the checkpoint's superseded list, so the model
		// sees the direction change.
		if superseded := supersededConstraintMatch(line, next.Constraints); superseded >= 0 {
			next.SupersededConstraints = append(next.SupersededConstraints, next.Constraints[superseded])
			delete(seen, anchorDedupKey(next.Constraints[superseded]))
			next.Constraints = slices.Delete(next.Constraints, superseded, superseded+1)
		}
		if virtualOriginal != "" && supersededConstraintMatch(line, []string{virtualOriginal}) >= 0 {
			next.SupersededConstraints = append(next.SupersededConstraints, virtualOriginal)
			virtualOriginal = ""
			delete(seen, originalKey)
		}
		// A new user instruction may restore an earlier direction. It cannot
		// remain labeled both active and superseded in the resulting checkpoint.
		next.SupersededConstraints = slices.DeleteFunc(next.SupersededConstraints, func(old string) bool {
			return anchorDedupKey(old) == key
		})
		seen[key] = struct{}{}
		if key == originalKey {
			virtualOriginal = line
			return
		}
		next.Constraints = append(next.Constraints, line)
	}
	for _, item := range constraintEvidenceInTimeOrder(evidenceItems) {
		if originalSource != "" && item.RequestSource == originalSource && virtualOriginal != "" {
			// An active original already has its own line. After supersession,
			// a later user restatement must pass through the reactivation fold.
			continue
		}
		appendConstraintLine(compactionEvidenceAnchorLine(item))
	}
	// Carry the previous superseded history forward, bounded so recursive
	// compaction cannot grow it without limit.
	if len(next.SupersededConstraints) > supersededConstraintMaxStored {

		next.SupersededConstraints = next.SupersededConstraints[len(next.SupersededConstraints)-supersededConstraintMaxStored:]
		log.Infof("compaction anchor superseded constraints bounded: kept=%d", len(next.SupersededConstraints))
	}
	preBound := len(next.Constraints)
	next.Constraints = boundAnchorConstraints(next.Constraints)
	if dropped := preBound - len(next.Constraints); dropped > 0 {
		next.OmittedNote = fmt.Sprintf("%d earlier constraint(s) omitted here; the full list remains in the archived session history", dropped)
		log.Infof("compaction anchor constraints overflow: dropped=%d kept=%d", dropped, len(next.Constraints))
	} else if previous.OmittedNote != "" {
		next.OmittedNote = previous.OmittedNote
	}
	decisions, dropped := boundUserDecisionAnchors(next.Decisions)
	next.Decisions = decisions
	if dropped > 0 {
		next.DecisionsOmittedNote = fmt.Sprintf("%d user decision(s) omitted from the bounded anchors; do not infer authorization from omitted decisions", dropped)
		log.Infof("compaction anchor user decisions overflow: dropped=%d kept=%d", dropped, len(next.Decisions))
	} else if previous.DecisionsOmittedNote != "" {
		next.DecisionsOmittedNote = previous.DecisionsOmittedNote
	}
	return next
}

func compactionConstraintAnchorLine(text string) string {
	return message.CompactionAnchorLine(text, utf8.RuneCountInString(text)+len([]rune("\n...\n")))
}

func compactionEvidenceAnchorLine(item evidenceItem) string {
	if item.AnchorText != "" {
		return compactionConstraintAnchorLine(item.AnchorText)
	}
	return message.CompactionAnchorLine(item.Excerpt, compactAnchorsOriginalConstraintChars)
}

func boundAnchorConstraints(constraints []string) []string {
	if len(constraints) <= compactAnchorsMaxConstraints {
		return constraints
	}
	keepNewest := compactAnchorsMaxConstraints - compactAnchorsKeepOldest
	out := make([]string, 0, compactAnchorsMaxConstraints)
	out = append(out, constraints[:compactAnchorsKeepOldest]...)
	return append(out, constraints[len(constraints)-keepNewest:]...)
}

func boundUserDecisionAnchors(decisions []string) ([]string, int) {
	bounded := boundAnchorConstraints(decisions)
	dropped := len(decisions) - len(bounded)
	// Fill the byte budget from the newest decision back and leave out whole
	// decisions that do not fit: an answer is never cut into a partial
	// authorization, and one oversized answer does not evict the others.
	keep := make([]bool, len(bounded))
	remaining := compactAnchorsDecisionMaxBytes
	for i := len(bounded) - 1; i >= 0; i-- {
		if n := len(bounded[i]); n <= remaining {
			keep[i] = true
			remaining -= n
			continue
		}
		dropped++
	}
	out := make([]string, 0, len(bounded))
	for i, decision := range bounded {
		if keep[i] {
			out = append(out, decision)
		}
	}
	return out, dropped
}

func anchorDedupKey(line string) string {
	return strings.ToLower(strings.Join(strings.Fields(line), " "))
}

func renderCompactionAnchors(anchors compactionAnchors) string {
	if anchors.empty() {
		return ""
	}
	var sb strings.Builder
	if request := strings.TrimSpace(anchors.OriginalRequest); request != "" {
		sb.WriteString(message.CompactionAnchorsRequestLabel)
		sb.WriteString("\n- ")
		sb.WriteString(request)
		sb.WriteByte('\n')
	}
	note := strings.TrimSpace(anchors.OmittedNote)
	if len(anchors.Constraints) > 0 || note != "" {
		sb.WriteString(message.CompactionAnchorsConstraintsLabel)
		sb.WriteByte('\n')
		for _, constraint := range anchors.Constraints {
			sb.WriteString("- ")
			sb.WriteString(constraint)
			sb.WriteByte('\n')
		}
		if note != "" {
			sb.WriteString(note)
			sb.WriteByte('\n')
		}
	}
	decisionsNote := strings.TrimSpace(anchors.DecisionsOmittedNote)
	if len(anchors.Decisions) > 0 || decisionsNote != "" {
		sb.WriteString(message.CompactionAnchorsDecisionsLabel)
		sb.WriteByte('\n')
		for _, decision := range anchors.Decisions {
			sb.WriteString("- ")
			sb.WriteString(decision)
			sb.WriteByte('\n')
		}
		if decisionsNote != "" {
			sb.WriteString(decisionsNote)
			sb.WriteByte('\n')
		}
	}
	if len(anchors.SupersededConstraints) > 0 {
		sb.WriteString(message.CompactionAnchorsSupersededLabel)
		sb.WriteByte('\n')
		for _, constraint := range anchors.SupersededConstraints {
			sb.WriteString("- ")
			sb.WriteString(constraint)
			sb.WriteByte('\n')
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

// supersededConstraintMaxStored bounds the carried-forward superseded history so
// recursive compaction cannot grow it without limit. The oldest superseded
// entries drop first — recent direction changes stay visible.
const supersededConstraintMaxStored = 8

// negationConstraintWords are prefixes that turn a constraint into a prohibition,
// used to pair "不要修改 X" with "修改 X" so a later contradictory instruction can
// supersede the earlier one instead of co-existing with it.
var negationConstraintWords = []string{
	"不要", "不能", "不可", "不得", "不必", "无须", "勿", "别",
	"do not", "don't", "must not", "should not", "never", "no longer", "not ",
}

// constraintNegationRest reports whether key begins with a negation prefix and,
// when so, returns the normalized remainder ("不要修改 X" → "修改 x").
func constraintNegationRest(key string) (string, bool) {
	for _, prefix := range negationConstraintWords {
		if rest, ok := strings.CutPrefix(key, prefix); ok {
			rest = strings.Join(strings.Fields(rest), " ")
			if rest != "" {
				return rest, true
			}
		}
	}
	return "", false
}

// supersededConstraintMatch finds an active constraint that the new line
// contradicts (a negation pair: "不要修改 X" vs "修改 X"), so the newest
// instruction supersedes the older one instead of both staying active.
// Returns the active index, or -1 when no contradiction exists.
func supersededConstraintMatch(line string, active []string) int {
	key := anchorDedupKey(line)
	rest, negated := constraintNegationRest(key)
	for i, old := range active {
		oldKey := anchorDedupKey(old)
		if oldKey == key {
			continue // handled by dedup, not supersession
		}
		if negated && oldKey == rest {
			return i
		}
		oldRest, oldNegated := constraintNegationRest(oldKey)
		if oldNegated && key == oldRest {
			return i
		}
	}
	return -1
}

// verifyAnchorsCoherence reports structural
// contradictions in the checkpoint anchors so a degraded checkpoint cannot
// silently ship. An empty result is the green state. It checks for duplicates,
// active constraints co-existing with a superseded copy, mutually contradictory
// active constraints, and repeated superseded lines.
func verifyAnchorsCoherence(anchors compactionAnchors) []string {
	var problems []string
	activeSeen := make(map[string]int, len(anchors.Constraints))
	for i, line := range anchors.Constraints {
		key := anchorDedupKey(line)
		if _, dup := activeSeen[key]; dup {
			problems = append(problems, fmt.Sprintf("constraint %q appears twice in the active list", line))
			continue
		}
		activeSeen[key] = i
	}
	supersededSeen := make(map[string]bool, len(anchors.SupersededConstraints))
	for _, line := range anchors.SupersededConstraints {
		key := anchorDedupKey(line)
		if supersededSeen[key] {
			problems = append(problems, fmt.Sprintf("superseded constraint %q appears twice", line))
		}
		supersededSeen[key] = true
		if _, active := activeSeen[key]; active {
			problems = append(problems, fmt.Sprintf("constraint %q is both active and superseded", line))
		}
	}
	for i, line := range anchors.Constraints {
		if idx := supersededConstraintMatch(line, anchors.Constraints[i+1:]); idx >= 0 {
			problems = append(problems, fmt.Sprintf("active constraints %q and %q contradict each other", line, anchors.Constraints[i+1+idx]))
		}
	}
	return problems
}

// withCompactionAnchors prefixes the model-written summary with the verbatim
// anchors block. It stays inside the checkpoint's summary region so existing
// readers (key-file extraction, TUI collapse) keep working unchanged.
func withCompactionAnchors(summary string, anchors compactionAnchors) string {
	body := renderCompactionAnchors(anchors)
	summary = strings.TrimSpace(summary)
	if body == "" {
		return summary
	}
	block := message.CompactionAnchorsOpenTag + body + message.CompactionAnchorsCloseTag
	if summary == "" {
		return block
	}
	return block + "\n\n" + summary
}

// formatCompactionAnchorsForSummarizePrompt renders the anchors for the
// summarize request. The instruction not to restate them lives in the
// compaction system prompt; this only carries the data.
func formatCompactionAnchorsForSummarizePrompt(anchors compactionAnchors) string {
	if body := renderCompactionAnchors(anchors); body != "" {
		return body
	}
	return "- (none)"
}
