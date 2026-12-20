package agent

import (
	"encoding/json"
	"strings"

	"github.com/keakon/chord/internal/agent/checkpointfmt"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/texttruncate"
	"github.com/keakon/chord/internal/tools"
)

// Typed checkpoint carry.
//
// A recursive chain of model-driven checkpoints re-summarizes the session at
// every step, and the model only ever submits the state it considers current.
// What must survive the recursion is the machine-carryable task state:
// model-reported completed work, decisions and open issues. It travels as a
// structured `## Typed Checkpoint State` block
// inside the checkpoint body, parsed back and re-merged by the next
// generation. The whole previous checkpoint body is deliberately NOT carried
// as natural-language Markdown: the model re-states its current objective
// each round, and narrative that a later checkpoint did not restate
// lives in the archived history files, not in a growing verbatim appendix.
//
// The typed block is a single JSON line (like the anchors tag) so the
// rendering, parsing and merging are all unambiguous and testable. Per-item
// and per-list limits bound the carried state: merged lists keep the newest
// entries (the current model's submission first, older carried entries after)
// and disclose what was dropped rather than silently presenting a list that
// looks complete.

const (
	// typedStateCarryMaxDecisions / MaxCompleted / MaxOpenIssues bound a
	// merged list, matching the per-field limits the compact_context argument
	// validator enforces on a fresh submission (internal/tools/
	// compact_context.go): the carried list can never grow past what a single
	// fresh submission could express.
	typedStateCarryMaxDecisions  = 8
	typedStateCarryMaxCompleted  = 12
	typedStateCarryMaxOpenIssues = tools.MaxCompactContextOpenIssues
	// typedStateCarryMaxItemRunes caps a single carried item. Items that
	// exceed it are truncated at a rune boundary with an explicit marker, so
	// a half item can never masquerade as a complete decision.
	typedStateCarryMaxItemRunes   = 400
	typedStateItemTruncatedSuffix = " [truncated]"
	// typedStateOmittedNote is appended to a rendered section that dropped
	// carried items to fit the list cap. The drop is disclosed, never silent:
	// the full record remains recoverable from the archived history files.
	typedStateOmittedNote = "- [older checkpoint item(s) omitted to bound the carried state; read the archive for the complete record.]"
	// typedStateUnreadableNote is appended when a checkpoint body carries a
	// typed block that cannot be parsed. Dropping an unreadable carry without
	// a note would read as a complete record of nothing.
	typedStateUnreadableNote = "- [prior checkpoint typed state was present but could not be read; consult the archived history for the complete record.]"

	// typedStateOpenIssuesOmittedNote discloses carried open issues dropped by
	// the shared open-issue budget. It is appended inside the ## Open Problems
	// section — where the reader looks for issues — rather than reusing the
	// generic carried-state note, which lands under the decisions it bounds.
	typedStateOpenIssuesOmittedNote = "- [older carried open issue(s) omitted to bound the carried state; read the archive for the complete record.]"
	// typedStateCarriedIssuesLabel introduces the historical open issues of a
	// checkpoint: issues an earlier generation confirmed that the current
	// submission did not restate. The label is the whole point of the split.
	// It tells the continuation these entries are not blockers of this
	// checkpoint and must not be re-investigated one by one, while keeping
	// them visible and recoverable so an unrestated risk is never silently
	// read as resolved. Like every other rendered checkpoint string it stays
	// ASCII, so the section renders identically in any locale.
	typedStateCarriedIssuesLabel = "Carried from earlier checkpoints and not restated here (historical, unconfirmed, not current blockers). Do not re-investigate each; re-check only what bears on the next step or acceptance:"
	// typedStateCarriedDecisionsLabel introduces the decisions an earlier
	// generation recorded that the current submission did not restate. The
	// agent records its own gates (authorization scope, run-once limits,
	// resource thresholds) as decisions; carried flat beside the fresh ones,
	// such a gate kept reading as current after the user had lifted it. The
	// label ranks them below the user's own words without deleting them.
	typedStateCarriedDecisionsLabel = "Carried agent decisions not restated here; they are not user constraints and yield to Session Anchors / User decisions; retire any that conflict:"
)

// checkpointTypedState is the machine-carryable task state a checkpoint
// carries across generations. It is exactly the state with a durable,
// cross-generation meaning; everything else the checkpoint renders (current
// user request and active objective) is resolved anew on every submission.
type checkpointTypedState struct {
	Completed          []string
	Decisions          []string
	OpenIssues         []string
	OpenIssuesComplete bool
	// CarriedOpenIssues is the historical open-issue bucket: issues an
	// earlier generation confirmed that the current submission did not
	// restate. They are deliberately NOT kept in OpenIssues — a carried-only
	// entry is no longer a blocker of this checkpoint, and rendering it beside
	// the fresh submission's issues made a stale item read exactly like a
	// freshly confirmed one. See mergeTypedStateOpenIssues.
	CarriedOpenIssues []string
	// CarriedDecisions is the same split for decisions: entries an earlier
	// generation recorded that the current submission did not restate. Unlike
	// open issues the split is unconditional — a decision the model did not
	// restate is never a decision of this checkpoint. See
	// mergeCheckpointTypedStates.
	CarriedDecisions []string
}

// typedStateFromArgs extracts the machine-carryable subset of a fresh
// compact_context submission.
func typedStateFromArgs(args tools.CompactContextArgs) checkpointTypedState {
	return checkpointTypedState{
		Completed:          append([]string(nil), args.Completed...),
		Decisions:          append([]string(nil), args.Decisions...),
		OpenIssues:         append([]string(nil), args.OpenIssues...),
		OpenIssuesComplete: args.OpenIssuesComplete,
	}
}

// typedStateSectionRanges returns the byte ranges of every standalone typed
// state heading in body. A section is located only by a full heading line at
// column zero (the same rule markdownSectionBounds uses for summary
// sections), so body text that merely quotes the heading mid-line can never
// be mistaken for the machine block; prose that happens to render the exact
// heading as its own line is only a candidate, and a candidate whose content
// is not a JSON document is skipped by the parsers below.
type typedSectionRange struct {
	headingStart int
	contentStart int
	contentEnd   int
}

func typedStateSectionRanges(body string) []typedSectionRange {
	if body == "" {
		return nil
	}
	var out []typedSectionRange
	search := 0
	for {
		rel := checkpointfmt.FindHeading(body[search:], message.CompactionTypedStateHeading)
		if rel < 0 {
			return out
		}
		headingStart := search + rel
		contentStart := headingStart + len(message.CompactionTypedStateHeading)
		contentEnd := checkpointfmt.SectionEnd(body, contentStart)
		out = append(out, typedSectionRange{headingStart: headingStart, contentStart: contentStart, contentEnd: contentEnd})
		search = contentStart
	}
}

// typedStateJSONLine returns the machine JSON payload of a typed-state
// section: the first non-empty line of the section body with the renderer's
// "- " bullet stripped. When the section's first content line is not a JSON
// document — a prose paragraph impersonating the heading, or a dangling
// heading with no payload — "" is returned so callers never carry or parse a
// non-machine block as typed state. Unknown JSON fields (for example a key a
// future version adds) are ignored by the caller's decoder; the section only
// has to be a JSON document to be treated as machine state.
func typedStateJSONLine(section string) string {
	for candidate := range strings.SplitSeq(section, "\n") {
		line := strings.TrimSpace(candidate)
		if line == "" {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "-"))
		if line == "" || !json.Valid([]byte(line)) {
			return ""
		}
		return line
	}
	return ""
}

// typedStateFromBody extracts the typed state block of a checkpoint body,
// distinguishing "no typed block" (found=false) from "a typed block exists but
// does not parse" (malformed=true) so a caller can disclose an unreadable
// carry instead of silently treating it as absent. Every standalone typed
// heading is a candidate; the first candidate whose payload is a valid JSON
// document wins, so a prose line quoting the heading ahead of the real block
// can no longer shadow it. A body whose only candidates do not parse reports
// malformed.
func typedStateFromBody(body string) (state checkpointTypedState, found bool, malformed bool) {
	ranges := typedStateSectionRanges(body)
	broken := false
	for _, r := range ranges {
		line := typedStateJSONLine(body[r.contentStart:r.contentEnd])
		if line == "" {
			broken = true
			continue
		}
		var decoded struct {
			Completed         []string `json:"completed"`
			Decisions         []string `json:"decisions"`
			OpenIssues        []string `json:"open_issues"`
			CarriedOpenIssues []string `json:"carried_open_issues"`
			CarriedDecisions  []string `json:"carried_decisions"`
		}
		if json.Unmarshal([]byte(line), &decoded) != nil {
			broken = true
			continue
		}
		return checkpointTypedState{
			Completed:         decoded.Completed,
			Decisions:         decoded.Decisions,
			OpenIssues:        decoded.OpenIssues,
			CarriedOpenIssues: boundTypedStateItems(decoded.CarriedOpenIssues),
			CarriedDecisions:  boundTypedStateItems(decoded.CarriedDecisions),
		}, true, false
	}
	if broken {
		return checkpointTypedState{}, true, true
	}
	return checkpointTypedState{}, false, false
}

// renderTypedStateJSON renders the typed state block as a single JSON line.
// Carried items over the per-item cap are truncated with an explicit marker;
// the JSON stays parseable by typedStateFromBody.
func renderTypedStateJSON(state checkpointTypedState) string {
	// OpenIssuesComplete is a declaration of the fresh submission only: the
	// merge reads it from the current generation, never from a carried block,
	// so it is not persisted.
	payload := struct {
		Completed         []string `json:"completed,omitempty"`
		Decisions         []string `json:"decisions,omitempty"`
		OpenIssues        []string `json:"open_issues,omitempty"`
		CarriedOpenIssues []string `json:"carried_open_issues,omitempty"`
		CarriedDecisions  []string `json:"carried_decisions,omitempty"`
	}{
		Completed:         boundTypedStateItems(state.Completed),
		Decisions:         boundTypedStateItems(state.Decisions),
		OpenIssues:        boundTypedStateItems(state.OpenIssues),
		CarriedOpenIssues: boundTypedStateItems(state.CarriedOpenIssues),
		CarriedDecisions:  boundTypedStateItems(state.CarriedDecisions),
	}
	data, err := jsonx.Marshal(payload)
	if err != nil {
		return "- (unavailable)"
	}
	// The line travels inside model-visible summary prose; escaping keeps
	// carried items from forging headings or tags there. typedStateFromBody
	// still round-trips the items: the escapes decode back to the original
	// characters.
	return "- " + string(jsonx.EscapeForPrompt(data))
}

// boundTypedStateItems caps a single item's length, truncating at a rune
// boundary with an explicit marker so a truncated item is never mistaken for
// a complete one.
func boundTypedStateItems(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		item = texttruncate.Runes(item, typedStateCarryMaxItemRunes, typedStateItemTruncatedSuffix)
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// mergeCheckpointTypedStates merges the carried state of the previous
// checkpoint with a fresh submission. The fresh submission wins: its items
// come first and fill the cap. Carried items fill the remaining list capacity
// oldest-last, and the entries that do
// not fit are dropped with a disclosed omission count instead of silently
// growing the list without bound. The returned lists are item-bounded; the
// readable sections may render fewer of them after the display-side
// de-duplication against completed work, while the machine typed block keeps
// the full carried lists because it is the only channel that hands retained
// state to the next checkpoint.
//
// Open issues are split only when the fresh submission explicitly marks its
// list complete; otherwise the incremental compact_context contract keeps
// omitted current issues active (see mergeTypedStateOpenIssues). Decisions
// are always split: the fresh submission's own decisions are this
// checkpoint's, and every carried one it did not restate goes to the
// labeled carried set, where it stays visible until retired.
// openIssuesOmitted is the part of omitted that the shared open-issue budget
// dropped, so the renderer can disclose it inside the ## Open Problems section
// rather than only under the decisions it also bounds.
func mergeCheckpointTypedStates(prior, current checkpointTypedState) (merged checkpointTypedState, omitted int, openIssuesOmitted int) {
	var dropped int
	merged.Completed, dropped = mergeTypedStateList(prior.Completed, current.Completed, typedStateCarryMaxCompleted)
	omitted += dropped
	merged.Completed = boundTypedStateItems(merged.Completed)
	merged.Decisions, merged.CarriedDecisions, dropped = mergeTypedStateSplit(current.Decisions, prior.Decisions, prior.CarriedDecisions, true, typedStateCarryMaxDecisions)
	omitted += dropped
	// Open issues do not merge flat: the current generation's own issues and
	// the historical ones it did not restate share one budget but stay in
	// separate sets, so a carried-only entry can never render as a current
	// blocker. See mergeTypedStateOpenIssues.
	merged.OpenIssues, merged.CarriedOpenIssues, openIssuesOmitted = mergeTypedStateOpenIssues(prior, current, typedStateCarryMaxOpenIssues)
	omitted += openIssuesOmitted
	return merged, omitted, openIssuesOmitted
}

// mergeTypedStateOpenIssues merges the open issues of a carried state with a
// fresh submission and splits them into the current generation's confirmed
// issues and the historical (carried-only, unconfirmed) ones.
//
// The split is opt-in. When the model supplies a complete snapshot, an issue
// it does not list is moved to the historical bucket so an old entry cannot
// read exactly like a freshly confirmed blocker. Without that declaration,
// the incremental tool contract keeps omitted issues current. The historical
// bucket keeps demoted entries recoverable and clearly labels them as such.
//
// Confirmed issues fill the budget first — the fresh submission's own
// declaration always wins — then the historical ones newest-first: an issue
// the prior generation confirmed but this one did not restate, then the older
// carried set. Entries past the shared cap are dropped and counted, so the
// renderer discloses the omission instead of presenting a bounded list as
// complete. Identity is checkpointItemKey across both buckets, so a
// restatement that matches the carried text after trimming surrounding
// whitespace — including a truncated entry copied verbatim with its marker —
// moves the entry into the confirmed set instead of duplicating it.
func mergeTypedStateOpenIssues(prior, current checkpointTypedState, cap int) (confirmed []string, carried []string, omitted int) {
	return mergeTypedStateSplit(current.OpenIssues, prior.OpenIssues, prior.CarriedOpenIssues, current.OpenIssuesComplete, cap)
}

// mergeTypedStateSplit merges one carried list that renders as two sets: the
// current generation's confirmed entries and the carried ones it did not
// restate. demotePrior moves the prior generation's confirmed entries that
// were not restated into the carried set; without it they stay confirmed.
// Confirmed entries fill the shared cap first, then prior confirmed, then the
// older carried set; entries past the cap are counted as omitted, and
// identity is checkpointItemKey across both sets.
func mergeTypedStateSplit(current, priorConfirmed, priorCarried []string, demotePrior bool, cap int) (confirmed []string, carried []string, omitted int) {
	if cap <= 0 {
		return nil, nil, len(current) + len(priorConfirmed) + len(priorCarried)
	}
	confirmed = make([]string, 0, min(cap, len(current)))
	seen := make(map[string]struct{}, min(cap, len(current)+len(priorConfirmed)+len(priorCarried)))
	// add records one candidate under its identity and reports whether the
	// caller should keep it. A duplicate is dropped silently (it is the same
	// entry, not a lost one); an entry past the shared cap is counted as
	// omitted.
	add := func(item string) bool {
		key := checkpointItemKey(item)
		if key == "" {
			return false
		}
		if _, dup := seen[key]; dup {
			return false
		}
		if len(confirmed)+len(carried) >= cap {
			omitted++
			return false
		}
		seen[key] = struct{}{}
		return true
	}
	for _, item := range current {
		if add(item) {
			confirmed = append(confirmed, item)
		}
	}
	for _, item := range priorConfirmed {
		if !add(item) {
			continue
		}
		// Open issues follow the incremental compact_context contract:
		// omission does not mean resolution, so a prior current issue stays
		// current unless the model explicitly supplied a complete snapshot.
		if demotePrior {
			carried = append(carried, item)
		} else {
			confirmed = append(confirmed, item)
		}
	}
	for _, item := range priorCarried {
		if add(item) {
			carried = append(carried, item)
		}
	}
	return boundTypedStateItems(confirmed), boundTypedStateItems(carried), omitted
}

func checkpointItemKey(item string) string {
	return strings.TrimSpace(item)
}

// mergeTypedStateList merges a carried list with a fresh submission, newest
// first, up to the list cap. The fresh submission's items come first; carried
// items fill the remaining slots oldest-last, and entries that do not fit are
// dropped with a disclosed omission count. Items with identical text are
// deduplicated across both lists (the fresh copy wins the slot): recursive
// checkpoints commonly restate a carried decision verbatim, and counting the
// duplicate as a fresh slot would halve the effective capacity of the merged
// list and force distinct carried items out of the bounded carry.
func mergeTypedStateList(prior, current []string, cap int) ([]string, int) {
	if cap <= 0 {
		return nil, len(prior) + len(current)
	}
	out := make([]string, 0, min(cap, len(current)+len(prior)))
	seen := make(map[string]struct{}, min(cap, len(current)+len(prior)))
	omitted := 0
	addUnique := func(items []string) {
		for _, item := range items {
			key := checkpointItemKey(item)
			if _, dup := seen[key]; dup {
				continue
			}
			if len(out) >= cap {
				omitted++
				continue
			}
			seen[key] = struct{}{}
			out = append(out, item)
		}
	}
	addUnique(current)
	addUnique(prior)
	return out, omitted
}
