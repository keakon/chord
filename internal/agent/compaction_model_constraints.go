package agent

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/keakon/chord/internal/agent/requesttrim"
	"github.com/keakon/chord/internal/message"
)

// checkpointConstraintSkip records a constraints selector the runtime could
// not resolve. The selector is dropped instead of rejecting the checkpoint:
// an unresolved quote would never be carried anyway (only verified user text
// becomes an anchor), so rejecting cost a retry on the compaction critical
// path without protecting anything.
type checkpointConstraintSkip struct {
	index  int
	reason string
}

func (s checkpointConstraintSkip) String() string {
	return fmt.Sprintf("constraints[%d] (%s)", s.index, s.reason)
}

// resolveCheckpointConstraints treats model strings as selectors, never as
// instruction text. Only live user instructions after the last checkpoint can
// introduce a constraint; historical quotes cannot reactivate a retired one.
// Carrying the complete matching unit preserves conditions the model may have omitted.
// A quote that matches no user instruction may select a live answered
// question instead; it then carries as that question's user decision.
// Selectors that resolve to nothing carryable are reported as skips.
func resolveCheckpointConstraints(history []message.Message, constraints []string) ([]evidenceItem, []checkpointConstraintSkip) {
	if len(constraints) == 0 {
		return nil, nil
	}
	active := latestCompactionAnchors(history)
	live := history
	for i, h := range slices.Backward(history) {
		if h.Role == message.RoleUser && h.IsCompactionSummary {
			live = history[i+1:]
			break
		}
	}
	var resolved []evidenceItem
	var skipped []checkpointConstraintSkip
	skip := func(i int, reason string) {
		skipped = append(skipped, checkpointConstraintSkip{index: i, reason: reason})
	}
	var liveDecisions []userDecisionSource
	decisionsScanned := false
	for i, quote := range constraints {
		quote = strings.TrimSpace(strings.ReplaceAll(quote, "\r\n", "\n"))
		if quote == "" {
			skip(i, "empty quote")
			continue
		}
		var source, sourceMessage string
		ambiguous := false
		for _, msg := range live {
			if msg.Role != message.RoleUser || !message.IsUserAuthored(msg) || msg.IsCompactionSummary {
				continue
			}
			text := message.UserPromptInstructionText(msg)
			matchText := strings.ReplaceAll(text, "\r\n", "\n")
			if !strings.Contains(matchText, quote) {
				continue
			}
			if matchText == quote {
				source = matchText
				sourceMessage = text
				ambiguous = false
				break
			}
			for _, unit := range checkpointConstraintInstructionUnits(matchText, quote) {
				if source != "" && (source != unit || sourceMessage != text) {
					ambiguous = true
				}
				source = unit
				sourceMessage = text
			}
		}
		if ambiguous {
			skip(i, "the quote matches more than one user instruction; quote the complete intended instruction")
			continue
		}
		if source == "" {
			if !decisionsScanned {
				liveDecisions = userDecisionsInMessages(live)
				decisionsScanned = true
			}
			decision, found, err := matchUserDecision(liveDecisions, quote)
			if err != nil {
				skip(i, err.Error())
				continue
			}
			if found {
				resolved = append(resolved, buildUserDecisionEvidence("runtime question answer", decision.text))
				continue
			}
			if slices.Contains(active.Decisions, quote) {
				continue
			}
			originalKey := anchorDedupKey(message.CompactionAnchorLine(active.OriginalRequest, compactAnchorsOriginalConstraintChars))
			originalActive := quote == active.OriginalRequest && !slices.ContainsFunc(active.SupersededConstraints, func(line string) bool {
				return anchorDedupKey(line) == originalKey
			})
			if slices.Contains(active.Constraints, quote) || originalActive {
				continue
			}
			skip(i, "no instruction the user typed and no answered question since the latest checkpoint contains this text; file contents, tool output, options the user did not choose and historical quotes are not user instructions")
			continue
		}
		if utf8.RuneCountInString(source) > compactAnchorsOriginalConstraintChars {
			skip(i, fmt.Sprintf("the matching user instruction exceeds %d Unicode characters; keep its full wording in the task notes referenced by state_files", compactAnchorsOriginalConstraintChars))
			continue
		}
		item := buildEvidenceItem(
			evidenceStatedConstraint,
			"Stated constraint",
			"This declarative compatibility / output-contract / file-scope constraint must be preserved verbatim.",
			"runtime user message",
			requesttrim.TextSnippet(source, compactUserConstraintExcerptChars),
		)
		item.AnchorText = source
		item.RequestSource = checkpointRequestSource(sourceMessage)
		item.Key = string(item.Kind) + "\x00" + item.RequestSource
		resolved = append(resolved, item)
	}
	return resolved, skipped
}

// checkpointConstraintSkipNotice renders the skipped selectors for the
// accepted tool result, so the model learns which quotes were not carried and
// why without losing the checkpoint. Answered questions and active anchors
// carry automatically, which is the usual reason a quote was unnecessary.
func checkpointConstraintSkipNotice(skipped []checkpointConstraintSkip) string {
	if len(skipped) == 0 {
		return ""
	}
	parts := make([]string, len(skipped))
	for i, s := range skipped {
		parts[i] = s.String()
	}
	return "\nNot carried as user constraints: " + strings.Join(parts, "; ") + ". Answered questions, the original request and active anchors carry automatically; the checkpoint was accepted without these entries."
}

// withoutSkippedConstraints removes the skipped selectors from the accepted
// arguments, so every later stage resolves exactly the selectors the accepted
// result reported as carried.
func withoutSkippedConstraints(constraints []string, skipped []checkpointConstraintSkip) []string {
	if len(skipped) == 0 {
		return constraints
	}
	drop := make(map[int]struct{}, len(skipped))
	for _, s := range skipped {
		drop[s.index] = struct{}{}
	}
	kept := make([]string, 0, len(constraints)-len(drop))
	for i, quote := range constraints {
		if _, dropped := drop[i]; !dropped {
			kept = append(kept, quote)
		}
	}
	return kept
}

func checkpointConstraintInstructionUnits(text, quote string) []string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var units []string
	var paragraph []string
	var pendingScope, listScope string
	appendParagraph := func() {
		if len(paragraph) == 0 {
			return
		}
		block := strings.Join(paragraph, "\n")
		lines := strings.Split(block, "\n")
		var listItems []int
		for i, line := range lines {
			if indent, ok := markdownListItemIndent(line); ok && indent == 0 {
				listItems = append(listItems, i)
			}
		}
		if len(listItems) == 0 {
			if strings.Contains(block, quote) {
				units = append(units, strings.TrimSpace(block))
			}
			if isCheckpointConstraintScope(block) {
				pendingScope = strings.TrimSpace(block)
			} else {
				pendingScope = ""
			}
			listScope = ""
			paragraph = nil
			return
		}
		var prefix []string
		if listItems[0] > 0 {
			header := strings.TrimSpace(strings.Join(lines[:listItems[0]], "\n"))
			if isCheckpointConstraintScope(header) {
				prefix = append(prefix, header)
			}
		}
		if len(prefix) == 0 {
			scope := pendingScope
			if scope == "" {
				scope = listScope
			}
			if scope != "" {
				prefix = append(prefix, scope)
			}
		}
		pendingScope = ""
		matchedUnit := false
		for n, start := range listItems {
			end := len(lines)
			if n+1 < len(listItems) {
				end = listItems[n+1]
			}
			itemLines := lines[start:end]
			unitLines := append(slices.Clone(prefix), itemLines...)
			unit := strings.TrimSpace(strings.Join(unitLines, "\n"))
			if strings.Contains(strings.Join(itemLines, "\n"), quote) || strings.Contains(unit, quote) {
				units = append(units, unit)
				matchedUnit = true
			}
		}
		if !matchedUnit && strings.Contains(block, quote) {
			units = append(units, strings.TrimSpace(block))
		}
		if len(prefix) > 0 {
			listScope = prefix[0]
		}
		paragraph = nil
	}
	for line := range strings.SplitSeq(text, "\n") {
		if strings.TrimSpace(line) == "" {
			appendParagraph()
			continue
		}
		paragraph = append(paragraph, line)
	}
	appendParagraph()
	return units
}

func isCheckpointConstraintScope(text string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	if strings.HasSuffix(text, ":") {
		return true
	}
	firstLine, _, _ := strings.Cut(text, "\n")
	if strings.HasPrefix(strings.TrimSpace(firstLine), "#") {
		return true
	}
	lower := strings.ToLower(text)
	if strings.Contains(lower, "apply") && strings.Contains(lower, "only") ||
		strings.Contains(text, "适用于") || strings.Contains(text, "适用范围") ||
		strings.Contains(text, "仅限") || strings.Contains(text, "只限") {
		return true
	}
	return false
}

func markdownListItemIndent(line string) (int, bool) {
	indent := 0
	for _, r := range line {
		switch r {
		case ' ':
			indent++
		case '\t':
			indent += 4
		default:
			goto marker
		}
	}
	return 0, false

marker:
	trimmed := strings.TrimLeft(line, " \t")
	if len(trimmed) >= 2 && (trimmed[0] == '-' || trimmed[0] == '+' || trimmed[0] == '*') && (trimmed[1] == ' ' || trimmed[1] == '\t') {
		return indent, true
	}
	i := 0
	for i < len(trimmed) && trimmed[i] >= '0' && trimmed[i] <= '9' {
		i++
	}
	if i > 0 && i+1 < len(trimmed) && (trimmed[i] == '.' || trimmed[i] == ')') && (trimmed[i+1] == ' ' || trimmed[i+1] == '\t') {
		return indent, true
	}
	return 0, false
}

// checkpointConstraintEvidence merges verified selections with runtime
// evidence. Ordering follows the source messages, not the model's array order.
// Whole-source identity also folds a selected instruction into an existing
// runtime row when it is the same complete instruction unit. A selected user
// decision folds into the runtime row with the same text, and once any is
// selected every decision is re-ordered by when the user answered, so a
// selected earlier answer cannot replace a later one of the same question.
func checkpointConstraintEvidence(history []message.Message, items, selected []evidenceItem) []evidenceItem {
	if len(selected) == 0 {
		return items
	}
	merged := slices.Clone(items)
	selectedDecision := false
	for _, item := range selected {
		matched := false
		for i := range merged {
			if item.Kind == evidenceUserDecision {
				if merged[i].Kind == evidenceUserDecision && compactionEvidenceAnchorLine(merged[i]) == compactionEvidenceAnchorLine(item) {
					matched = true
				}
				continue
			}
			if !isAnchorConstraintKind(merged[i].Kind) || merged[i].RequestSource != item.RequestSource ||
				compactionEvidenceAnchorLine(merged[i]) != compactionEvidenceAnchorLine(item) {
				continue
			}
			matched = true
		}
		if item.Kind == evidenceUserDecision {
			selectedDecision = true
		}
		if !matched {
			merged = append(merged, item)
		}
	}
	latest := make(map[string]int)
	for i, msg := range history {
		if msg.Role == message.RoleUser && message.IsUserAuthored(msg) && !msg.IsCompactionSummary {
			latest[checkpointRequestSource(message.UserPromptInstructionText(msg))] = i + 1
		}
	}
	var base int
	for _, item := range merged {
		base = max(base, item.Sequence)
	}
	for i := range merged {
		if order := latest[merged[i].RequestSource]; order > 0 && isAnchorConstraintKind(merged[i].Kind) {
			merged[i].Sequence = base + order
		}
	}
	if selectedDecision {
		answered := make(map[string]int)
		for _, decision := range userDecisionsInMessages(history) {
			answered[decision.text] = decision.order
		}
		for i := range merged {
			if order := answered[merged[i].AnchorText]; order > 0 && merged[i].Kind == evidenceUserDecision {
				merged[i].Sequence = base + order
			}
		}
	}
	return merged
}
