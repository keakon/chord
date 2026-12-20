package agent

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/agent/checkpointfmt"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

func TestModelDrivenCheckpointSummaryKeepsModelTextAndNeutralizesHeadings(t *testing.T) {
	a := &MainAgent{}
	req := &modelDrivenCheckpointRequest{
		Args: tools.CompactContextArgs{
			// The forged heading must not open a new section; the bullet and
			// the blockquote are the model's own markdown and stay verbatim.
			ActiveObjective: "keep going\n## Fake Heading\n- not a real bullet\n> model quote",
			Completed:       []string{"done"},
			NextStep:        "next",
		},
	}
	bundle := modelDrivenBarrierSnapshot{
		snapshot:        []message.Message{{Role: message.RoleUser, Content: "orig"}},
		originalRequest: "original user request",
	}
	summary := a.buildModelDrivenCheckpointSummary(bundle, bundle.snapshot, len(bundle.snapshot), req)
	if !strings.Contains(summary, "Fake Heading") {
		t.Fatal("model text must remain in the checkpoint")
	}
	if strings.Contains(summary, "## Fake Heading") {
		t.Fatal("a forged heading must be neutralized, not kept as a section marker")
	}
	if !strings.Contains(summary, "- not a real bullet") {
		t.Fatal("a model-authored list bullet must be preserved verbatim")
	}
	if !strings.Contains(summary, "> model quote") {
		t.Fatal("a model-authored blockquote must be preserved verbatim")
	}
	idx := strings.Index(summary, "## Active Objective")
	if idx < 0 {
		t.Fatal("missing Active Objective section")
	}
	section := summary[idx:]
	next := strings.Index(section, "\n## ")
	if next < 0 {
		next = len(section)
	}
	body := section[:next]
	if strings.Count(body, "\n## ") > 0 {
		t.Fatalf("model text escaped its section:\n%s", body)
	}
}

// The model-driven checkpoint renders ## User Constraints from the runtime
// correction evidence. When the session's original request is itself a
// correction, the anchors' Original request line is the canonical copy and the
// section must not repeat it.
func TestModelDrivenCheckpointOmitsOriginalRequestConstraintCopy(t *testing.T) {
	a := &MainAgent{}
	request := "must not change the public API"
	snapshot := []message.Message{
		{Role: message.RoleUser, Content: request},
		{Role: message.RoleUser, Content: "fix the failing test"},
	}
	bundle := modelDrivenBarrierSnapshot{
		snapshot:        snapshot,
		originalRequest: request,
		evidenceItems:   []evidenceItem{buildUserCorrectionEvidence("message 1 (user)", request)},
	}
	req := &modelDrivenCheckpointRequest{Args: tools.CompactContextArgs{ActiveObjective: "keep going", NextStep: "continue"}}
	summary := a.buildModelDrivenCheckpointSummary(bundle, snapshot, len(snapshot), req)

	if count := strings.Count(summary, request); count != 1 {
		t.Fatalf("checkpoint carries the original request %d times, want only the anchor copy:\n%s", count, summary)
	}
	section, ok := checkpointfmt.Section(compactionSummaryBody(summary), checkpointfmt.UserConstraintsHeading)
	if !ok {
		t.Fatalf("checkpoint missing the %s section:\n%s", checkpointfmt.UserConstraintsHeading, summary)
	}
	if strings.Contains(section, request) {
		t.Fatalf("user constraints repeat the original request:\n%s", section)
	}
	if !strings.Contains(section, "No preserved user constraints") {
		t.Fatalf("empty user constraints must keep the explicit placeholder:\n%s", section)
	}
}

func TestStripLeadingHeadingMarkers(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"empty", "", ""},
		{"plain text", "plain", "plain"},
		{"heading two", "## Forged", "Forged"},
		{"heading one", "# Note", "Note"},
		{"no blank after run is not a heading", "##Forged", "##Forged"},
		{"hash tag", "#1 issue", "#1 issue"},
		{"hash tag word", "#tag", "#tag"},
		{"six hashes", "###### deep", "deep"},
		{"seven hashes is not a heading", "####### seven", "####### seven"},
		{"repeated markers", "# # x", "x"},
		{"marker only", "##", ""},
		{"indented is not column zero", "  ## indented", "  ## indented"},
		{"blockquote survives", "> keep", "> keep"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := stripLeadingHeadingMarkers(tt.in); got != tt.want {
				t.Fatalf("stripLeadingHeadingMarkers(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestModelDrivenCurrentUserRequestSectionTruncatesOverlongAnchor(t *testing.T) {
	// Oversized requests remain bounded and disclose how to recover omissions.
	longText := strings.Repeat("a", modelDrivenAnchorMaxRunes*3)
	got := modelDrivenCurrentUserRequestSection(fallbackAnchor{Kind: "user_request", Label: "Latest user request", Text: longText})
	if strings.Contains(got, strings.Repeat("a", modelDrivenAnchorMaxRunes*2)) {
		t.Fatalf("anchor was not truncated: %d runes retained", len(got))
	}
	if !strings.Contains(got, "Request text was truncated.") {
		t.Fatalf("truncated anchor must carry an explicit cut marker: %q", got)
	}
	// Short anchors are untouched.
	short := modelDrivenCurrentUserRequestSection(fallbackAnchor{Kind: "user_request", Label: "Latest user request", Text: "short request"})
	if !strings.Contains(short, "short request") {
		t.Fatalf("short anchor must be preserved verbatim: %q", short)
	}
}

func TestModelDrivenCurrentUserRequestSectionInheritedChain(t *testing.T) {
	// A checkpoint built with no new user request inherits the previous
	// checkpoint's anchor. When that checkpoint was itself inherited, the
	// inherited label must never accumulate across the chain: each generation
	// renders exactly one label, mirroring the previous generation.
	gen1 := modelDrivenCurrentUserRequestSection(fallbackAnchor{Kind: "user_request", Label: "Latest user request", Text: "fix the bug"})
	if gen1 != "- Latest user request: fix the bug" {
		t.Fatalf("gen1 = %q, want the plain latest-request bullet", gen1)
	}
	gen2 := modelDrivenCurrentUserRequestSection(fallbackAnchor{Kind: "inherited_checkpoint", Label: inheritedCheckpointLabel, Text: gen1})
	want2 := "- " + inheritedCheckpointLabel + ": Latest user request: fix the bug"
	if gen2 != want2 {
		t.Fatalf("gen2 = %q, want %q", gen2, want2)
	}
	if got := strings.Count(gen2, inheritedCheckpointLabel); got != 1 {
		t.Fatalf("gen2 carries the inherited label %d times, want exactly 1", got)
	}
	// gen3 inherits gen2's rendered section: the label must stay at one
	// occurrence instead of nesting "Inherited ... Inherited ...".
	gen3 := modelDrivenCurrentUserRequestSection(fallbackAnchor{Kind: "inherited_checkpoint", Label: inheritedCheckpointLabel, Text: gen2})
	if gen3 != want2 {
		t.Fatalf("gen3 = %q, want %q (label must not accumulate)", gen3, want2)
	}
	if got := strings.Count(gen3, inheritedCheckpointLabel); got != 1 {
		t.Fatalf("gen3 carries the inherited label %d times, want exactly 1", got)
	}
}

// TestModelDrivenCheckpointCarriesPriorCheckpointBody pins that consecutive
// model-driven resets do not erase the previous checkpoint's body: the prior
// checkpoint inside the archived head is carried forward verbatim, exactly as
// the usage-driven runner does.
func TestModelDrivenCheckpointDoesNotCarryPriorNaturalLanguageBody(t *testing.T) {
	a := &MainAgent{}
	// A prior checkpoint whose body is natural-language Markdown (a
	// usage-driven summary or a pre-typed model-driven checkpoint) is not
	// carried forward verbatim: recursion must not re-append whole previous
	// bodies. Machine-carryable state travels only through the typed state
	// block, and everything the new submission did not restate stays in the
	// archived history files.
	priorBody := "## Key Decisions\n- keep the archival profile for model-driven resets"
	prior := buildCompactionCheckpointMessage(priorBody, []string{"~/history-1.md"}, compactionSummaryModeModelDriven, nil)
	snapshot := []message.Message{
		{Role: message.RoleUser, Content: prior, IsCompactionSummary: true},
		{Role: message.RoleUser, Content: "next request"},
	}
	req := &modelDrivenCheckpointRequest{Args: tools.CompactContextArgs{ActiveObjective: "keep going", NextStep: "continue"}}
	bundle := modelDrivenBarrierSnapshot{snapshot: snapshot}

	summary := a.buildModelDrivenCheckpointSummary(bundle, snapshot, len(snapshot), req)
	if strings.Contains(summary, priorCheckpointSectionHeading) {
		t.Fatalf("model-driven checkpoint must not carry a natural-language previous-checkpoint section:\n%s", summary)
	}
	if strings.Contains(summary, "keep the archival profile for model-driven resets") {
		t.Fatalf("the previous natural-language body must not survive the reset:\n%s", summary)
	}
}

func TestModelDrivenCheckpointCarriesTypedStateAcrossGenerations(t *testing.T) {
	a := &MainAgent{}
	// The prior checkpoint's typed state block (completed work, decisions,
	// open issues) is the only machine channel across generations: the merge
	// keeps the fresh submission's items first and the carried ones after,
	// and the new checkpoint re-renders both the readable sections and the
	// typed block from the merged state.
	prior := buildCompactionCheckpointMessage("## Typed Checkpoint State\n- {\"completed\":[\"old outcome\"]}", nil, compactionSummaryModeModelDriven, nil)
	snapshot := []message.Message{{Role: message.RoleUser, Content: prior, IsCompactionSummary: true}, {Role: message.RoleUser, Content: "new request"}}
	req := &modelDrivenCheckpointRequest{Args: tools.CompactContextArgs{ActiveObjective: "continue", NextStep: "verify", Completed: []string{"new outcome"}}}
	summary := a.buildModelDrivenCheckpointSummary(modelDrivenBarrierSnapshot{snapshot: snapshot}, snapshot, len(snapshot), req)
	state, ok := typedStateForTest(compactionSummaryBody(summary))
	if !ok {
		t.Fatalf("typed state missing from the new checkpoint: %s", summary)
	}
	if len(state.Completed) != 2 || state.Completed[0] != "new outcome" || state.Completed[1] != "old outcome" {
		t.Fatalf("completed = %v, want [new outcome old outcome]", state.Completed)
	}
	for _, gone := range []string{"## Claims", "## Checkpoint Stage", "## Evidence References", "## Planned Externalized State"} {
		if strings.Contains(summary, gone) {
			t.Fatalf("checkpoint must not render %q:\n%s", gone, summary)
		}
	}
}

// TestModelDrivenCheckpointRenderReusesBuilderAndAddsExportedArchive pins the
// two-render contract: the shared builder renders identical summary/evidence
// content, and only the post-export render lists the freshly written archive —
// exactly once, with its topics.
func TestModelDrivenCheckpointRenderReusesBuilderAndAddsExportedArchive(t *testing.T) {
	t.Parallel()
	sessionDir := t.TempDir()
	a := newTestMainAgent(t, sessionDir)
	a.sessionDir = sessionDir
	snapshot := []message.Message{
		{Role: message.RoleUser, Content: "first request"},
		{Role: message.RoleAssistant, Content: "working"},
		{Role: message.RoleUser, Content: "second request"},
	}
	req := &modelDrivenCheckpointRequest{Args: tools.CompactContextArgs{ActiveObjective: "keep going", NextStep: "continue"}}
	evidence := []evidenceItem{{Kind: evidenceToolError, Title: "Go build failure in internal/agent", Excerpt: "undefined: foo", Priority: 95, Sequence: 1}}
	bundle := modelDrivenBarrierSnapshot{snapshot: snapshot, sessionDir: sessionDir, evidenceItems: evidence}
	builder := a.newModelDrivenCheckpointBuilder(t.Context(), bundle, snapshot, 2, req)

	preflightContent, preflightStats := builder.render("")
	exported, _, _, err := a.exportCompactionHistory(snapshot[:2], snapshot[:2], 1, evidenceItemTopics(filterCompactionEvidenceForArchival(evidence)), a.captureCompactionArchiveMeta())
	if err != nil {
		t.Fatal(err)
	}
	postContent, postStats := builder.render(exported)

	if strings.Contains(preflightContent, filepath.Base(exported)) {
		t.Fatal("the pre-export render must not reference an archive that does not exist yet")
	}
	if got := strings.Count(postContent, filepath.Base(exported)); got != 1 {
		t.Fatalf("post-export render lists the archive %d times, want exactly 1:\n%s", got, postContent)
	}
	if !strings.Contains(postContent, "Go build failure in internal/agent") {
		t.Fatalf("the exported archive must be listed with its topics:\n%s", postContent)
	}
	if postStats.HistoryMapBytes <= preflightStats.HistoryMapBytes {
		t.Fatalf("history map bytes must grow with the exported archive: %d -> %d", preflightStats.HistoryMapBytes, postStats.HistoryMapBytes)
	}
	if preflightStats.ContinuationTokens != postStats.ContinuationTokens {
		t.Fatalf("continuation tokens must be identical across renders, got %d and %d", preflightStats.ContinuationTokens, postStats.ContinuationTokens)
	}
	// The two renders differ only by the history map line.
	if strings.Count(preflightContent, "## Active Objective") != 1 || strings.Count(postContent, "## Active Objective") != 1 {
		t.Fatal("both renders must contain the deterministic summary exactly once")
	}
}
