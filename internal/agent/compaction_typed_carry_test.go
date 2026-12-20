package agent

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

// The rendered line travels inside model-visible summary prose, so carried
// items must not forge headings or tags there. The escapes still round-trip:
// typedStateFromBody decodes them back to the original characters.
func TestRenderTypedStateEscapesTagForgingItems(t *testing.T) {
	t.Parallel()
	state := checkpointTypedState{
		Decisions:  []string{"keep the " + message.SystemReminderOverlayClose + " boundary"},
		OpenIssues: []string{"quote <b> & <i> markup"},
	}
	rendered := renderTypedStateJSON(state)
	if strings.ContainsAny(rendered, "<>") {
		t.Fatalf("rendered typed state carries literal angle brackets: %s", rendered)
	}
	parsed, ok := typedStateForTest(message.CompactionTypedStateHeading + "\n" + rendered)
	if !ok {
		t.Fatalf("escaped typed state did not parse back: %s", rendered)
	}
	if len(parsed.Decisions) != 1 || parsed.Decisions[0] != state.Decisions[0] {
		t.Fatalf("escaped decision did not round-trip: %+v", parsed.Decisions)
	}
	if len(parsed.OpenIssues) != 1 || parsed.OpenIssues[0] != state.OpenIssues[0] {
		t.Fatalf("escaped open issue did not round-trip: %+v", parsed.OpenIssues)
	}
}

func TestParseTypedStateRoundTripsThroughCheckpointBody(t *testing.T) {
	state := checkpointTypedState{
		Decisions:  []string{"keep the parser contract", "drop the shim"},
		OpenIssues: []string{"port the loader"},
		Completed:  []string{"parser tested"},
	}
	body := "## Key Decisions\n- keep the parser contract\n\n## Typed Checkpoint State\n" + renderTypedStateJSON(state)
	parsed, ok := typedStateForTest(body)
	if !ok {
		t.Fatal("typed state not found in body")
	}
	if strings.Join(parsed.Decisions, "|") != strings.Join(state.Decisions, "|") {
		t.Fatalf("decisions = %v, want %v", parsed.Decisions, state.Decisions)
	}
	if strings.Join(parsed.OpenIssues, "|") != strings.Join(state.OpenIssues, "|") || strings.Join(parsed.Completed, "|") != strings.Join(state.Completed, "|") {
		t.Fatalf("parsed = %+v, want %+v", parsed, state)
	}
	if _, ok := typedStateForTest("## Key Decisions\n- plain body"); ok {
		t.Fatal("body without a typed block must not parse")
	}
	if _, ok := typedStateForTest(""); ok {
		t.Fatal("empty body must not parse")
	}
}

func TestParseTypedStateIgnoresUnknownJSONFields(t *testing.T) {
	// A block that carries a JSON field the typed decoder does not declare is
	// still machine state: encoding/json ignores unknown fields, so a future
	// key added by a newer writer must never make an old reader drop the
	// decisions it does understand.
	body := "## Typed Checkpoint State\n- {\"unknown_key\":[\"x\"],\"stage_id\":\"impl\",\"claims\":{\"c\":{\"kind\":\"observed\"}},\"decisions\":[\"d1\"]}"
	state, ok := typedStateForTest(body)
	if !ok {
		t.Fatal("typed state with an unknown field must parse")
	}
	if strings.Join(state.Decisions, "|") != "d1" {
		t.Fatalf("decisions = %v, want [d1]", state.Decisions)
	}
}

func TestMergeTypedStateKeepsNewestAndDisclosesOmission(t *testing.T) {
	prior := checkpointTypedState{
		Decisions: []string{"d-old-1", "d-old-2", "d-old-3"},
	}
	current := checkpointTypedState{
		Decisions:  []string{"d-new-1", "d-new-2"},
		OpenIssues: []string{"issue-new"},
	}
	// Decisions cap is 8, so nothing is dropped here; the fresh submission's
	// items are the stated set and the carried ones follow in their own set.
	merged, omitted, _ := mergeCheckpointTypedStates(prior, current)
	if omitted != 0 {
		t.Fatalf("omitted = %d, want 0", omitted)
	}
	if strings.Join(merged.Decisions, "|") != "d-new-1|d-new-2" || strings.Join(merged.CarriedDecisions, "|") != "d-old-1|d-old-2|d-old-3" {
		t.Fatalf("decisions = %v carried = %v", merged.Decisions, merged.CarriedDecisions)
	}

	// Exceeding the cap drops the oldest carried entries (the fresh
	// submission always fits) and reports the omission count: 10 carried
	// entries compete for 6 remaining slots after the fresh 2, so 4 drop.
	over := checkpointTypedState{}
	for i := range typedStateCarryMaxDecisions + 2 {
		over.Decisions = append(over.Decisions, "old-"+string(rune('a'+i)))
	}
	merged, omitted, _ = mergeCheckpointTypedStates(over, current)
	if got := len(typedStateAllDecisions(merged)); got != typedStateCarryMaxDecisions {
		t.Fatalf("merged decisions = %d, want cap %d", got, typedStateCarryMaxDecisions)
	}
	if omitted != 4 {
		t.Fatalf("omitted = %d, want 4", omitted)
	}
	if merged.Decisions[0] != "d-new-1" || merged.Decisions[1] != "d-new-2" {
		t.Fatalf("fresh submission items must come first: %v", merged.Decisions)
	}

	// Every bounded list contributes to the disclosure count, not only
	// decisions. Current entries beyond a cap are bounded as well.
	tooMany := checkpointTypedState{}
	for i := range typedStateCarryMaxOpenIssues + 2 {
		tooMany.OpenIssues = append(tooMany.OpenIssues, "issue-"+string(rune('a'+i)))
	}
	for i := range typedStateCarryMaxCompleted + 2 {
		tooMany.Completed = append(tooMany.Completed, "done-"+string(rune('a'+i)))
	}
	merged, omitted, _ = mergeCheckpointTypedStates(checkpointTypedState{}, tooMany)
	if len(merged.OpenIssues) != typedStateCarryMaxOpenIssues || len(merged.Completed) != typedStateCarryMaxCompleted {
		t.Fatalf("current typed lists exceeded bounds: open=%d completed=%d", len(merged.OpenIssues), len(merged.Completed))
	}
	if omitted != 4 {
		t.Fatalf("current typed list omissions = %d, want 4", omitted)
	}

	// A carried item past the per-item cap is bounded on the way back out of
	// the merge, so the readable sections and the typed block can never
	// diverge on the same decision.
	oversizedPrior := checkpointTypedState{Decisions: []string{strings.Repeat("x", typedStateCarryMaxItemRunes+50)}}
	merged, omitted, _ = mergeCheckpointTypedStates(oversizedPrior, current)
	if omitted != 0 {
		t.Fatalf("omitted = %d, want 0", omitted)
	}
	for _, item := range merged.Decisions {
		if utf8.RuneCountInString(item) > typedStateCarryMaxItemRunes+len(typedStateItemTruncatedSuffix) {
			t.Fatalf("merged decision not item-bounded: %d runes", utf8.RuneCountInString(item))
		}
	}
}

func TestRenderTypedStateBoundsOversizedCarriedItem(t *testing.T) {
	state := checkpointTypedState{Decisions: []string{strings.Repeat("x", typedStateCarryMaxItemRunes+50)}}
	rendered := renderTypedStateJSON(state)
	if !strings.Contains(rendered, typedStateItemTruncatedSuffix) {
		t.Fatalf("oversized carried item must be explicitly truncated: %s", rendered)
	}
	if strings.Contains(rendered, strings.Repeat("x", typedStateCarryMaxItemRunes+10)) {
		t.Fatal("truncated item leaked beyond the bound")
	}
	parsed, ok := typedStateForTest("## Typed Checkpoint State\n" + rendered)
	if !ok || !strings.HasSuffix(parsed.Decisions[0], typedStateItemTruncatedSuffix) {
		t.Fatalf("truncated item must parse back with its marker: %+v ok=%v", parsed, ok)
	}

	// Multibyte content truncates at a rune boundary without corrupting UTF-8.
	long := strings.Repeat("保持顺序", 110) // 440 runes > 400 cap
	multi := checkpointTypedState{Decisions: []string{long}}
	out := renderTypedStateJSON(multi)
	if !strings.Contains(out, typedStateItemTruncatedSuffix) {
		t.Fatalf("multibyte item must be truncated: %s", out)
	}
	parsed, ok = typedStateForTest("## Typed Checkpoint State\n" + out)
	if !ok || !utf8.ValidString(parsed.Decisions[0]) {
		t.Fatalf("truncated multibyte item must stay valid UTF-8: %+v ok=%v", parsed, ok)
	}
	if utf8.RuneCountInString(parsed.Decisions[0]) >= utf8.RuneCountInString(multi.Decisions[0]) {
		t.Fatalf("truncated item did not shrink: %q", parsed.Decisions[0])
	}
}

func TestCheckpointBodyTypedStateSurvivesGenerationChain(t *testing.T) {
	// Three generations: each build merges the previous typed block and
	// re-renders it, so decisions accumulate up to the cap with the newest
	// submission always first, and the omission is disclosed on the round
	// that would overflow.
	a := &MainAgent{}
	generation := func(prior string, decisions []string) string {
		snapshot := []message.Message{{Role: message.RoleUser, Content: prior, IsCompactionSummary: true}, {Role: message.RoleUser, Content: "continue"}}
		req := &modelDrivenCheckpointRequest{Args: tools.CompactContextArgs{ActiveObjective: "continue", NextStep: "go", Decisions: decisions}}
		return a.buildModelDrivenCheckpointSummary(modelDrivenBarrierSnapshot{snapshot: snapshot}, snapshot, len(snapshot), req)
	}
	// Build a prior checkpoint with a typed block.
	first := generation("", []string{"d1"})
	second := generation(first, []string{"d2"})
	third := generation(second, []string{"d3"})
	// Generation 2 carries d1 (from the first typed block) plus d2; generation
	// 3 carries all three, newest submission first.
	assertDecisions := func(summary string, want ...string) {
		t.Helper()
		state, ok := typedStateForTest(compactionSummaryBody(summary))
		if !ok {
			t.Fatalf("typed block missing from generation:\n%s", summary)
		}
		for _, item := range want {
			if !containsString(typedStateAllDecisions(state), item) {
				t.Fatalf("decisions = %v, want it to contain %q", typedStateAllDecisions(state), item)
			}
		}
	}
	assertDecisions(second, "d1", "d2")
	assertDecisions(third, "d1", "d2", "d3")
	if strings.Contains(compactionSummaryBody(third), priorCheckpointSectionHeading) {
		t.Fatal("no generation may carry a natural-language previous-checkpoint section")
	}
}

func containsString(items []string, want string) bool {
	return slices.Contains(items, want)
}

// typedStateForTest is the two-value convenience form of typedStateFromBody
// the tests use: a parseable typed block (found and not malformed). Blocks
// that must distinguish the malformed case call typedStateFromBody directly.
func typedStateForTest(body string) (checkpointTypedState, bool) {
	state, found, malformed := typedStateFromBody(body)
	return state, found && !malformed
}

// typedStateAllDecisions lists every carried decision, the stated ones first:
// survival assertions do not care which side of the split an entry is on.
func typedStateAllDecisions(state checkpointTypedState) []string {
	return append(slices.Clone(state.Decisions), state.CarriedDecisions...)
}

func TestMergeTypedStateListDeduplicatesAcrossGenerations(t *testing.T) {
	// A recursive checkpoint chain restates carried decisions verbatim (the
	// summarizer folded the previous block into the fresh submission). Each
	// restated copy must not consume a fresh slot: distinct carried items stay
	// in the bounded list instead of being squeezed out by duplicates that look
	// new.
	prior := benchmarkTypedCheckpointList("same", typedStateCarryMaxDecisions)
	current := []string{benchmarkTypedCheckpointList("same", typedStateCarryMaxDecisions)[0]} // restates only the first
	merged, omitted := mergeTypedStateList(prior, current, typedStateCarryMaxDecisions)
	if len(merged) != typedStateCarryMaxDecisions {
		t.Fatalf("merged length = %d, want the full cap %d with duplicates collapsed", len(merged), typedStateCarryMaxDecisions)
	}
	if merged[0] != prior[0] {
		t.Fatalf("fresh-restated copy must win the first slot: %q", merged[0])
	}
	for _, want := range prior {
		if !containsString(merged, want) {
			t.Fatalf("deduplicated merge dropped a distinct carried item %q: %v", want, merged)
		}
	}
	if omitted != 0 {
		t.Fatalf("omitted = %d, want 0 when duplicates collapse within the cap", omitted)
	}

	// Without the dedupe every restated copy of one identical item claims a
	// fresh slot; all of them collapse onto the single distinct text.
	same := benchmarkTypedCheckpointList("same", 1)[0]
	over := make([]string, 0, typedStateCarryMaxDecisions+1)
	for i := 0; i <= typedStateCarryMaxDecisions; i++ {
		over = append(over, same)
	}
	merged, omitted = mergeTypedStateList(nil, over, typedStateCarryMaxDecisions)
	if len(merged) != 1 {
		t.Fatalf("deduplicated single-item list length = %d, want 1", len(merged))
	}
	// Duplicates collapse without consuming a slot, so they disclose nothing:
	// no distinct carried content was dropped by the cap.
	if omitted != 0 {
		t.Fatalf("omitted = %d, want 0 for duplicate-only input", omitted)
	}
}

func TestMergeTypedStateListDeduplicatesWhitespace(t *testing.T) {
	merged, omitted := mergeTypedStateList(nil, []string{"  decision one  ", "decision one", "decision two"}, typedStateCarryMaxDecisions)
	if omitted != 0 {
		t.Fatalf("omitted = %d, want 0", omitted)
	}
	if len(merged) != 2 || merged[0] != "  decision one  " || merged[1] != "decision two" {
		t.Fatalf("merged = %q, want the first presentation of each distinct item", merged)
	}
}

func TestRemoveCheckpointItemsDropsOnlyCompletedDuplicates(t *testing.T) {
	items := []string{"done item", "still open", "Done item."}
	kept := removeCheckpointItems(items, []string{"done item"})
	if len(kept) != 2 || kept[0] != "still open" || kept[1] != "Done item." {
		t.Fatalf("kept = %q, want only exact normalized duplicate removed", kept)
	}
}

func TestTypedStateFromBodyDistinguishesMalformedBlock(t *testing.T) {
	if _, found, malformed := typedStateFromBody(""); found || malformed {
		t.Fatalf("empty body: found=%v malformed=%v, want neither", found, malformed)
	}
	if _, found, malformed := typedStateFromBody("## Key Decisions\n- plain body"); found || malformed {
		t.Fatalf("body without typed block: found=%v malformed=%v, want neither", found, malformed)
	}
	if _, found, malformed := typedStateFromBody("## Typed Checkpoint State\n- not json"); !found || !malformed {
		t.Fatalf("present-but-broken block: found=%v malformed=%v, want both", found, malformed)
	}
	if _, found, malformed := typedStateFromBody("## Typed Checkpoint State\n- {\"decisions\":[\"d1\"]}"); !found || malformed {
		t.Fatalf("valid block: found=%v malformed=%v, want found-only", found, malformed)
	}
}

// TestMergePriorTypedCheckpointStateReadsFullBodyBeyondDisplayTruncation pins
// the full-body parse end to end: the typed JSON line sits near the end of a
// checkpoint body that exceeds compactCheckpointCarryMaxChars, and the prior
// merge must still parse it. The display carry is now composed so the typed
// section survives the truncation, so merging against the display body keeps
// the carried state instead of silently dropping it.
func TestMergePriorTypedCheckpointStateReadsFullBodyBeyondDisplayTruncation(t *testing.T) {
	req := &modelDrivenCheckpointRequest{Args: tools.CompactContextArgs{
		ActiveObjective: "continue",
		NextStep:        "go",
		Decisions:       []string{"fresh-decision"},
	}}
	messages := []message.Message{benchmarkPriorTypedCheckpointMessage()}
	full := latestPriorCheckpointStrippedBody(messages)
	if full == "" {
		t.Fatal("prior checkpoint body must be found")
	}
	if runeCount(full) <= compactCheckpointCarryMaxChars {
		t.Fatal("fixture prior body must exceed the display carry cap to pin the truncation bug")
	}
	display := latestPriorCheckpointBody(messages)
	// The natural-language part is capped at the rune budget; the retained
	// typed section is the machine-carryable exemption, so the whole display
	// body may exceed it. What must hold is that the typed JSON survived and
	// stays parseable.
	if _, found, malformed := typedStateFromBody(display); !found || malformed {
		t.Fatalf("display carry must keep a parseable typed block found=%v malformed=%v:\n%s", found, malformed, display)
	}
	prelude := display
	if before, _, ok := strings.Cut(display, message.CompactionTypedStateHeading); ok {
		prelude = before
	}
	if runeCount(prelude) > compactCheckpointCarryMaxChars {
		t.Fatalf("natural-language display carry exceeded the rune cap: %d", runeCount(prelude))
	}
	// The merge works against the stripped full body (the head scanner passes
	// the raw body to the merge).
	merged, _, _, malformed := mergePriorTypedCheckpointState(req, full)
	if malformed {
		t.Fatal("full body with a valid typed block must not report malformed")
	}
	if merged == req {
		t.Fatal("merge must return a distinct request when a typed block is carried")
	}
	hasCarriedDecision := false
	for _, item := range merged.CarriedDecisions {
		if strings.HasPrefix(item, "carried-d-") {
			hasCarriedDecision = true
		}
	}
	if !hasCarriedDecision || !slices.Equal(merged.Args.Decisions, []string{"fresh-decision"}) {
		t.Fatalf("full-body merge must carry prior-only decisions behind the fresh one: %v / %v", merged.Args.Decisions, merged.CarriedDecisions)
	}
}

func runeCount(s string) int {
	n := 0
	for range s {
		n++
	}
	return n
}

// TestMergePriorTypedCheckpointStateDisclosesUnreadableCarry pins the
// malformed path: a prior body carrying a typed block that cannot be parsed
// must surface as malformed so the renderer can disclose it (the decision
// section gains typedStateUnreadableNote) instead of silently reading the
// carry as empty.
func TestMergePriorTypedCheckpointStateDisclosesUnreadableCarry(t *testing.T) {
	req := &modelDrivenCheckpointRequest{Args: tools.CompactContextArgs{
		ActiveObjective: "continue",
		NextStep:        "go",
		Decisions:       []string{"fresh-decision"},
	}}
	prior := "## Current User Request\n- continue\n\n## Typed Checkpoint State\n- {this is not valid json"
	merged, _, _, malformed := mergePriorTypedCheckpointState(req, prior)
	if !malformed {
		t.Fatal("unparseable typed block must report malformed")
	}
	if merged != req {
		t.Fatalf("malformed carry must leave the submission untouched, got %+v", merged.Args)
	}

	// End to end through the render chain: the note must land in the summary.
	a := &MainAgent{}
	snapshot := []message.Message{
		{Role: message.RoleUser, Content: prior, IsCompactionSummary: true},
		{Role: message.RoleUser, Content: "continue"},
	}
	summary := a.buildModelDrivenCheckpointSummary(modelDrivenBarrierSnapshot{snapshot: snapshot}, snapshot, len(snapshot), req)
	body := compactionSummaryBody(summary)
	if !strings.Contains(body, typedStateUnreadableNote) {
		t.Fatalf("unreadable carry must be disclosed in the checkpoint:\n%s", body)
	}
}

// TestTypedCarrySurvivesUsageSummaryBetweenModelDrivenCheckpoints pins the
// usage-summary carry gap: a usage-driven summary sandwiched between two
// model-driven checkpoints declares no typed block itself, so the third
// generation merges against the nearest older checkpoint message that does
// carry one instead of silently dropping the first generation's
// machine-carryable state.
func TestTypedCarrySurvivesUsageSummaryBetweenModelDrivenCheckpoints(t *testing.T) {
	a := &MainAgent{}
	round1Req := &modelDrivenCheckpointRequest{Args: tools.CompactContextArgs{
		ActiveObjective: "continue",
		NextStep:        "go",
		Decisions:       []string{"d1: model-driven decision"},
		Completed:       []string{"feature works"},
	}}
	one := []message.Message{
		{Role: message.RoleUser, Content: "first request"},
		{Role: message.RoleAssistant, Content: "first work"},
	}
	first := a.buildModelDrivenCheckpointSummary(modelDrivenBarrierSnapshot{snapshot: one}, one, len(one), round1Req)
	firstMsg := message.Message{Role: message.RoleUser, Content: first, IsCompactionSummary: true, CompactionSummaryMode: compactionSummaryModeModelDriven}

	// The usage-driven summary is the newest checkpoint and carries no typed
	// block of its own; the model-driven checkpoint it replaced still exists
	// as an older message in this head.
	usageBody := buildCompactionCheckpointMessage(
		"## Current User Request\n- continue the work\n\n## Progress\n- summarized progress",
		nil, message.CompactionSummaryModeModelSummary, nil)
	usageMsg := message.Message{Role: message.RoleUser, Content: usageBody, IsCompactionSummary: true, CompactionSummaryMode: message.CompactionSummaryModeModelSummary}

	round3Req := &modelDrivenCheckpointRequest{Args: tools.CompactContextArgs{
		ActiveObjective: "continue",
		NextStep:        "go",
		Decisions:       []string{"d3: fresh decision"},
	}}
	three := []message.Message{firstMsg, usageMsg, {Role: message.RoleUser, Content: "second request"}}
	third := a.buildModelDrivenCheckpointSummary(modelDrivenBarrierSnapshot{snapshot: three}, three, len(three), round3Req)
	state, ok := typedStateForTest(compactionSummaryBody(third))
	if !ok {
		t.Fatalf("round-3 checkpoint must carry a typed block:\n%s", third)
	}
	if !containsString(state.CarriedDecisions, "d1: model-driven decision") {
		t.Fatalf("first generation's decision must survive the usage summary in between: %v", typedStateAllDecisions(state))
	}
	if state.Decisions[0] != "d3: fresh decision" {
		t.Fatalf("fresh decision must lead: %v", state.Decisions)
	}
	if !containsString(state.Completed, "feature works") {
		t.Fatalf("first generation's progress must survive the usage summary in between: %v", state.Completed)
	}
}

// TestTypedCarryRecoveredFromUsageCheckpointAppendix pins the appendix half
// of the typed-carry recovery: when an intermediate usage-driven compaction
// archives a model-driven checkpoint, the model-driven body survives inside
// the newer summary's `## Previous Checkpoint` appendix (appendPriorCheckpointCarry runs
// on every mode, so the appendix always lands inside the summary body, before
// the [Context compressed] marker). The next model-driven generation must
// parse the raw body — not just the appendix-stripped body — to recover the
// typed line from the appendix.
func TestTypedCarryRecoveredFromUsageCheckpointAppendix(t *testing.T) {
	a := &MainAgent{}
	appendix := "## Key Decisions\n- carried via appendix\n\n## Typed Checkpoint State\n" +
		renderTypedStateJSON(checkpointTypedState{Decisions: []string{"d1: archived decision"}, OpenIssues: []string{"o1: archived issue"}})
	// Mirrors the usage-driven runner: appendPriorCheckpointCarry appends the
	// prior checkpoint body to the summary TEXT, and the checkpoint wrapper
	// is built around that text afterwards — so the appendix sits inside the
	// [Context Summary]..[Context compressed] body, never after the wrapper.
	summary := "## Current User Request\n- continue\n\n## Progress\n- summarized\n\n" + priorCheckpointSectionHeading + "\n" + appendix
	usageMsg := message.Message{
		Role:                  message.RoleUser,
		Content:               buildCompactionCheckpointMessage(summary, nil, message.CompactionSummaryModeModelSummary, nil),
		IsCompactionSummary:   true,
		CompactionSummaryMode: message.CompactionSummaryModeModelSummary,
	}

	req := &modelDrivenCheckpointRequest{Args: tools.CompactContextArgs{
		ActiveObjective: "continue",
		NextStep:        "go",
		Decisions:       []string{"d3: fresh decision"},
	}}
	snapshot := []message.Message{usageMsg, {Role: message.RoleUser, Content: "second request"}}
	third := a.buildModelDrivenCheckpointSummary(modelDrivenBarrierSnapshot{snapshot: snapshot}, snapshot, len(snapshot), req)
	state, ok := typedStateForTest(compactionSummaryBody(third))
	if !ok {
		t.Fatalf("round-3 checkpoint must carry a typed block:\n%s", third)
	}
	if !containsString(state.CarriedDecisions, "d1: archived decision") {
		t.Fatalf("typed state carried inside the Previous Checkpoint appendix must be merged: %v", typedStateAllDecisions(state))
	}
	if state.Decisions[0] != "d3: fresh decision" {
		t.Fatalf("fresh decision must lead: %v", state.Decisions)
	}
	if !containsString(state.OpenIssues, "o1: archived issue") {
		t.Fatalf("carried open issue must merge from the appendix: %+v", state)
	}
}

// TestTypedStateSurvivesTwoRealGenericAppliesIntoModelDriven drives the typed
// carry through real generic build + apply rounds: a model-driven checkpoint
// that carries typed state is archived by a usage-driven apply, then archived
// again by a second usage-driven apply, and only then does a model-driven
// generation merge the carried state. Each usage apply really replaces the
// transcript (ReplacePrefixAtomic), so the model-driven checkpoint of round 0
// is gone from the live context after the first usage apply and its typed
// block can only survive inside the carried `## Previous Checkpoint` appendix
// chain. A generic carry that stripped the appendix before extracting the
// typed state would silently sever the chain by the second usage round.
func TestTypedStateSurvivesTwoRealGenericAppliesIntoModelDriven(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")
	a.requestBatches.reserve(a.sessionEpoch, 0)

	// Round 0: real context plus a model-driven checkpoint carrying typed
	// state.
	mdSummary := "## Current User Request\n- finish the loader\n\n## Active Objective\n- port it\n\n## Key Decisions\n- fresh loader note\n\n## Typed Checkpoint State\n" +
		renderTypedStateJSON(checkpointTypedState{
			Decisions: []string{"d1: loader port complete"},
		})
	mdMsg := message.Message{
		Role:                  message.RoleUser,
		Content:               buildCompactionCheckpointMessage(mdSummary, nil, compactionSummaryModeModelDriven, nil),
		IsCompactionSummary:   true,
		CompactionSummaryMode: compactionSummaryModeModelDriven,
	}
	for i := range 4 {
		a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: fmt.Sprintf("base message %d", i)})
	}
	a.ctxMgr.Append(mdMsg)

	genericApply := func(planID uint64) message.Message {
		t.Helper()
		snapshot := a.ctxMgr.Snapshot()
		draft, err := a.produceCompactionDraftAsync(t.Context(), a.testCompactionInput(snapshot, false, planID,
			compactionTarget{sessionEpoch: a.sessionEpoch}, len(snapshot), compactionProfileArchival,
			snapshot[0].Content, nil, a.captureCompactionArchiveMeta()))
		if err != nil {
			t.Fatalf("produce usage draft: %v", err)
		}
		if draft.Skip || len(draft.NewMessages) == 0 {
			t.Fatalf("unexpected usage draft: %+v", draft)
		}
		if err := a.applyCompactionDraft(draft); err != nil {
			t.Fatalf("apply usage draft: %v", err)
		}
		applied := a.ctxMgr.Snapshot()
		if len(applied) != 1 {
			t.Fatalf("usage apply must leave exactly the checkpoint, got %d messages", len(applied))
		}
		return applied[0]
	}

	// First generic build + apply archives the model-driven checkpoint; the
	// typed JSON must survive inside the carried appendix of the new usage
	// checkpoint.
	cp1 := genericApply(1)
	if !strings.Contains(cp1.Content, "d1: loader port complete") {
		t.Fatalf("first usage checkpoint must carry the typed state in its appendix:\n%s", cp1.Content)
	}

	// Second generic build + apply archives the first usage checkpoint. The
	// generic carry strips the previous `## Previous Checkpoint` appendix
	// before re-carrying; the typed state it contained must be extracted and
	// re-appended as its own machine block instead of being stripped away.
	for i := range 3 {
		a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: fmt.Sprintf("continuation message %d", i)})
	}
	cp2 := genericApply(2)
	if !strings.Contains(cp2.Content, "d1: loader port complete") {
		t.Fatalf("second usage checkpoint must keep the typed state across the appendix strip:\n%s", cp2.Content)
	}

	// A following model-driven generation merges the typed state out of the
	// second usage checkpoint instead of silently losing the round-0
	// decisions.
	head := a.ctxMgr.Snapshot()
	req := &modelDrivenCheckpointRequest{Args: tools.CompactContextArgs{
		ActiveObjective: "continue",
		NextStep:        "go",
		Decisions:       []string{"fresh decision"},
	}}
	third := a.buildModelDrivenCheckpointSummary(modelDrivenBarrierSnapshot{snapshot: head}, head, len(head), req)
	state, found, malformed := typedStateFromBody(compactionSummaryBody(third))
	if !found || malformed {
		t.Fatalf("model-driven generation after two usage applies must carry a parseable typed block found=%v malformed=%v:\n%s", found, malformed, third)
	}
	if !containsString(state.CarriedDecisions, "d1: loader port complete") {
		t.Fatalf("round-0 decision must survive two real generic applies: %v", typedStateAllDecisions(state))
	}
	if state.Decisions[0] != "fresh decision" {
		t.Fatalf("fresh decision must lead: %v", state.Decisions)
	}
}

// TestTypedCarrySurvivesOverLimitAppendixThroughUsageSummary drives the
// over-limit carry chain end to end: a model-driven checkpoint whose typed
// JSON line sits past the display carry cap (filler pushes the body past the
// rune budget) is archived by a usage-driven compaction. The runner's verbatim
// carry truncates the natural-language body from the top and — with the fix —
// retains the typed section after it, so the next model-driven generation can
// parse the prior decisions and progress out of the `## Previous Checkpoint`
// appendix instead of silently losing them.
func TestTypedCarrySurvivesOverLimitAppendixThroughUsageSummary(t *testing.T) {
	a := &MainAgent{}
	// A model-driven checkpoint body whose typed line sits after the rune cap.
	priorState := checkpointTypedState{
		Decisions: []string{"d1: model-driven decision"},
		Completed: []string{"feature works"},
	}
	typedLine := renderTypedStateJSON(priorState)
	filler := strings.Repeat("- carried natural-language line that keeps the body comfortably past the rune budget of the display carry cap\n", 60)
	mdSummary := "## Current User Request\n- refactor the loader\n\n## Progress\n- done\n\n## Key Decisions\n" + filler + "## Typed Checkpoint State\n" + typedLine
	if runeCount(mdSummary) <= compactCheckpointCarryMaxChars {
		t.Fatal("fixture model-driven body must exceed the display carry cap")
	}
	mdMsg := message.Message{
		Role:                  message.RoleUser,
		Content:               buildCompactionCheckpointMessage(mdSummary, nil, compactionSummaryModeModelDriven, nil),
		IsCompactionSummary:   true,
		CompactionSummaryMode: compactionSummaryModeModelDriven,
	}

	// Usage-driven runner equivalence: the previous checkpoint body is carried
	// verbatim (now with the typed section retained past the truncation) and
	// the usage summary is wrapped around it.
	carry := latestPriorCheckpointBody([]message.Message{mdMsg})
	if carry == "" || !strings.Contains(carry, message.CompactionTypedStateHeading) {
		t.Fatalf("usage-driven carry must retain the typed section:\n%s", carry)
	}
	usageSummary := "## Current User Request\n- continue\n\n## Progress\n- summarized\n\n" + priorCheckpointSectionHeading + "\n" + carry
	usageMsg := message.Message{
		Role:                  message.RoleUser,
		Content:               buildCompactionCheckpointMessage(usageSummary, nil, message.CompactionSummaryModeModelSummary, nil),
		IsCompactionSummary:   true,
		CompactionSummaryMode: message.CompactionSummaryModeModelSummary,
	}

	// The next model-driven generation must still recover the typed state from
	// the appendix (the pre-fix carry dropped the line, leaving the raw-body
	// fallback nothing to find).
	priorTyped, broken := latestPriorTypedCheckpointBody([]message.Message{usageMsg})
	if broken {
		t.Fatal("over-limit appendix must not read as an unreadable typed block")
	}
	if priorTyped == "" {
		t.Fatal("typed state must be recoverable from the over-limit appendix")
	}
	state, found, malformed := typedStateFromBody(priorTyped)
	if !found || malformed {
		t.Fatalf("appendix typed state must parse found=%v malformed=%v:\n%s", found, malformed, priorTyped)
	}
	if !containsString(state.Decisions, "d1: model-driven decision") {
		t.Fatalf("prior decision lost across the over-limit appendix: %v", state.Decisions)
	}
	if !containsString(state.Completed, "feature works") {
		t.Fatalf("prior progress lost across the over-limit appendix: %v", state.Completed)
	}

	// Full render chain: the third generation merges the recovered state.
	req := &modelDrivenCheckpointRequest{Args: tools.CompactContextArgs{
		ActiveObjective: "continue",
		NextStep:        "go",
		Decisions:       []string{"d3: fresh decision"},
	}}
	snapshot := []message.Message{usageMsg, {Role: message.RoleUser, Content: "second request"}}
	third := a.buildModelDrivenCheckpointSummary(modelDrivenBarrierSnapshot{snapshot: snapshot}, snapshot, len(snapshot), req)
	thirdState, ok := typedStateForTest(compactionSummaryBody(third))
	if !ok {
		t.Fatalf("round-3 checkpoint must carry a typed block:\n%s", third)
	}
	if !containsString(thirdState.CarriedDecisions, "d1: model-driven decision") {
		t.Fatalf("first generation's decision must survive the over-limit appendix: %v", typedStateAllDecisions(thirdState))
	}
	if !containsString(thirdState.Completed, "feature works") {
		t.Fatalf("first generation's progress must survive the over-limit appendix: %v", thirdState.Completed)
	}
}

// TestMergeCheckpointTypedStatesSplitsCarriedDecisions pins that a decision
// the fresh submission does not restate is carried in its own labeled set: an
// agent gate the user has since relaxed must not keep reading as a decision of
// the current checkpoint, but it is not deleted either.
func TestMergeCheckpointTypedStatesSplitsCarriedDecisions(t *testing.T) {
	const gate = "run the load benchmark only after free memory reaches 60%"
	prior := checkpointTypedState{
		Decisions:        []string{gate, "keep the arena allocator"},
		CarriedDecisions: []string{"retry each shard at most once"},
	}
	current := checkpointTypedState{Decisions: []string{"keep the arena allocator", "batch the parser writes"}}
	merged, omitted, _ := mergeCheckpointTypedStates(prior, current)
	if !slices.Equal(merged.Decisions, current.Decisions) {
		t.Fatalf("stated decisions = %q, want %q", merged.Decisions, current.Decisions)
	}
	if want := []string{gate, "retry each shard at most once"}; !slices.Equal(merged.CarriedDecisions, want) || omitted != 0 {
		t.Fatalf("carried decisions = %q (omitted %d), want %q", merged.CarriedDecisions, omitted, want)
	}

	// The carried set shares the decision cap with the stated set.
	many := checkpointTypedState{}
	for i := range typedStateCarryMaxDecisions {
		many.Decisions = append(many.Decisions, fmt.Sprintf("decision %d", i))
	}
	bounded, omitted, _ := mergeCheckpointTypedStates(prior, many)
	if len(bounded.Decisions)+len(bounded.CarriedDecisions) != typedStateCarryMaxDecisions || omitted != 3 {
		t.Fatalf("decision carry must stay bounded: %+v omitted=%d", bounded, omitted)
	}

	// The carried set round-trips through the typed block, retirement reaches
	// it, and the Key Decisions section renders it behind its label.
	request := &modelDrivenCheckpointRequest{Args: tools.CompactContextArgs{
		Decisions:    current.Decisions,
		RetiredItems: []string{"retry each shard at most once"},
	}}
	mergedReq, _, _, malformed := mergePriorTypedCheckpointState(request, message.CompactionTypedStateHeading+"\n"+renderTypedStateJSON(prior))
	if malformed || !slices.Equal(mergedReq.CarriedDecisions, []string{gate}) {
		t.Fatalf("retired carried decision survived: %+v", mergedReq)
	}
	state, ok := typedStateForTest(message.CompactionTypedStateHeading + "\n" + renderTypedCheckpointState(mergedReq))
	if !ok || !slices.Equal(state.CarriedDecisions, []string{gate}) || !slices.Equal(state.Decisions, current.Decisions) {
		t.Fatalf("typed block lost the decision split: %+v", state)
	}
	section := renderKeyDecisionsSection(mergedReq)
	labelAt := strings.Index(section, typedStateCarriedDecisionsLabel)
	if labelAt < 0 || strings.Index(section, "batch the parser writes") > labelAt || strings.Index(section, gate) < labelAt {
		t.Fatalf("carried decisions must render behind their label:\n%s", section)
	}

	// Restating a carried decision moves it back to the stated set.
	restated, _, _ := mergeCheckpointTypedStates(merged, checkpointTypedState{Decisions: []string{gate}})
	if !slices.Equal(restated.Decisions, []string{gate}) || slices.Contains(restated.CarriedDecisions, gate) {
		t.Fatalf("restated decision stayed carried: %+v", restated)
	}
}
